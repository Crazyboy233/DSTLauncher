// Package modmgr 实现模组的搜索、下载、启用禁用与配置下发。
//
// 模组在 DST 中有两种来源：
//   - 创意工坊（UGC）：modoverrides.lua 中以 ["workshop-1234567890"] 形式引用
//   - 本地模组：直接从 ugc_mods / mods 目录读取
//
// 配置下发的核心是读写 modoverrides.lua，这是 Lua table 格式，
// 不用引入 Lua 解析器，只做结构化文本处理即可，避免引入额外依赖。
package modmgr

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"dst-windows/internal/config"
	"dst-windows/internal/textutil"
	"dst-windows/internal/workshop"
)

// Mod 表示一个模组的完整信息。
type Mod struct {
	ID           string                 `json:"id"`         // workshop-1234567890
	WorkshopID   string                 `json:"workshopId"` // 纯数字 ID
	Name         string                 `json:"name"`
	Enabled      bool                   `json:"enabled"`
	Installed    bool                   `json:"installed"` // 本地是否有实体文件
	Config       map[string]interface{} `json:"config"`    // mod_config 配置项
	Priority     int                    `json:"priority"`
	DownloadedAt string                 `json:"downloadedAt"`
	Size         int64                  `json:"size"`
	// ClientOnly 取自 modinfo.lua 的 client_only_mod。
	// 引擎在专用服务器上会直接过滤这类模组，启用它不会加载任何东西。
	ClientOnly bool `json:"clientOnly"`
	// Registered 表示 Steam 是否已在 acf 里登记该工坊模组。
	// 未登记的目录引擎看不见（静默忽略），必须重新下载才会登记。
	Registered bool `json:"registered"`
}

// Overrides 解析后的 modoverrides.lua 结构。
type Overrides struct {
	// 顺序保持与原文件一致
	Order    []string
	Enabled  map[string]bool
	Config   map[string]map[string]interface{}
	Priority map[string]int
}

// NewOverrides 创建一个空的 overrides 结构。
func NewOverrides() *Overrides {
	return &Overrides{
		Enabled:  make(map[string]bool),
		Config:   make(map[string]map[string]interface{}),
		Priority: make(map[string]int),
	}
}

// 解析 modoverrides.lua 用到的正则。
//
// 注意：块结构（模组块、configuration_options 块）绝不能用非贪婪正则提取。
// 曾经用 `\["..."\]\s*=\s*\{(.*?)\n\s*\}` 匹配，遇到嵌套大括号时会被
// configuration_options 的右括号提前截断，导致参数丢失、并解析出一个
// 名为 "configuration_options" 的伪配置项。块结构一律用括号配对处理。
var (
	modKeyRe   = regexp.MustCompile(`\["([^"]+)"\]\s*=\s*\{`)
	enabledRe  = regexp.MustCompile(`\benabled\s*=\s*(true|false)`)
	priorityRe = regexp.MustCompile(`\bpriority\s*=\s*(\d+)`)
)

// ParseOverrides 解析 modoverrides.lua 内容。
func ParseOverrides(content string) *Overrides {
	o := NewOverrides()
	// 去除 BOM 与注释，避免注释里的括号干扰匹配
	clean := stripLuaComments(stripBOM(content))

	for _, loc := range modKeyRe.FindAllStringSubmatchIndex(clean, -1) {
		id := clean[loc[2]:loc[3]]

		// loc[1] 指向 '{' 之后，回退一格拿到左括号
		open := loc[1] - 1
		closeIdx := matchBrace(clean, open)
		if closeIdx < 0 {
			continue // 括号不配对，跳过这个模组而不是整份文件失败
		}
		body := clean[open+1 : closeIdx]
		o.Order = append(o.Order, id)

		// 先把 configuration_options 块摘出去，避免其中的同名键
		// （例如某个配置项就叫 enabled）污染外层的 enabled/priority
		scalar := body
		if coOpen := findKeyBlock(body, "configuration_options"); coOpen >= 0 {
			if coClose := matchBrace(body, coOpen); coClose > coOpen {
				scalar = body[:coOpen] + body[coClose+1:]
				if opts := parseTopLevelKV(body[coOpen+1 : coClose]); len(opts) > 0 {
					o.Config[id] = opts
				}
			}
		}

		if em := enabledRe.FindStringSubmatch(scalar); em != nil {
			o.Enabled[id] = em[1] == "true"
		}
		if pm := priorityRe.FindStringSubmatch(scalar); pm != nil {
			if n, err := strconv.Atoi(pm[1]); err == nil {
				o.Priority[id] = n
			}
		}
	}
	return o
}

// matchBrace 返回与 s[open] 处 '{' 配对的 '}' 下标，找不到返回 -1。
// 会跳过字符串字面量与注释，因此 "}" 之类的内容不会干扰配对。
func matchBrace(s string, open int) int {
	if open < 0 || open >= len(s) || s[open] != '{' {
		return -1
	}
	depth := 0
	for i := open; i < len(s); i++ {
		if next, ok := skipLuaTrivia(s, i); ok {
			i = next - 1
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// findKeyBlock 定位 `key = {` 中左大括号的下标，找不到返回 -1。
func findKeyBlock(s, key string) int {
	re := regexp.MustCompile(`\b` + key + `\s*=\s*\{`)
	loc := re.FindStringIndex(s)
	if loc == nil {
		return -1
	}
	return loc[1] - 1
}

// parseTopLevelKV 解析一个 Lua 表体中的顶层 key = value。
// 嵌套表（如某个配置项自带 options）不写入配置，直接跳过。
func parseTopLevelKV(body string) map[string]interface{} {
	opts := make(map[string]interface{})
	for _, item := range splitLuaTables(body) {
		eq := indexOutsideString(item, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(item[:eq])
		val := strings.TrimSpace(item[eq+1:])
		if key == "" || val == "" || strings.ContainsAny(val, "{}") {
			continue
		}
		opts[key] = parseLuaValue(val)
	}
	return opts
}

// indexOutsideString 返回 target 在 s 中首个不在字符串字面量内的下标。
func indexOutsideString(s string, target byte) int {
	inStr := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = true
			quote = c
		default:
			if c == target {
				return i
			}
		}
	}
	return -1
}

// parseLuaValue 解析 Lua 字面量为 Go 值。
func parseLuaValue(s string) interface{} {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), ","))

	// 带引号的字符串：去引号并还原 formatLuaValue 写入的转义
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return unescapeLuaString(s[1 : len(s)-1])
	}

	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	case "nil", "none", "":
		return nil
	}
	// 尝试解析数字
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n
	}
	return s
}

// unescapeLuaString 还原字符串字面量中的转义序列。
// 除了常见的 \n \t，还必须支持 Lua 的十进制字节转义 \ddd
// （如 "\231\129\181\231\149\140" 就是 UTF-8 的「灵界」）：
// 不少中文 mod 用它把名字/配置项字符串整体编码，不还原会显示成一串数字。
func unescapeLuaString(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			sb.WriteByte(s[i])
			continue
		}
		i++
		switch c := s[i]; c {
		case 'n':
			sb.WriteByte('\n')
		case 't':
			sb.WriteByte('\t')
		case 'r':
			sb.WriteByte('\r')
		case 'a':
			sb.WriteByte('\a')
		case 'b':
			sb.WriteByte('\b')
		case 'f':
			sb.WriteByte('\f')
		case 'v':
			sb.WriteByte('\v')
		case '\\', '"', '\'':
			sb.WriteByte(c)
		case 'x':
			// \xXX：最多两位十六进制
			end := i + 1
			for end < len(s) && end < i+3 && isHexDigit(s[end]) {
				end++
			}
			if end > i+1 {
				if v, err := strconv.ParseUint(s[i+1:end], 16, 8); err == nil {
					sb.WriteByte(byte(v))
					i = end - 1
					continue
				}
			}
			sb.WriteByte('x')
		case 'z':
			// \z 吞掉后续空白
			for i+1 < len(s) && (s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\n' || s[i+1] == '\r') {
				i++
			}
		default:
			if c >= '0' && c <= '9' {
				// \ddd：最多三位十进制，按原始字节写入
				end := i
				for end < len(s) && end < i+3 && s[end] >= '0' && s[end] <= '9' {
					end++
				}
				if v, err := strconv.Atoi(s[i:end]); err == nil && v <= 255 {
					sb.WriteByte(byte(v))
					i = end - 1
					continue
				}
				sb.WriteByte(c)
				continue
			}
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// formatLuaValue 将 Go 值渲染为 Lua 字面量。
func formatLuaValue(v interface{}) string {
	switch val := v.(type) {
	case nil:
		return "nil"
	case bool:
		if val {
			return "true"
		}
		return "false"
	case string:
		// 转义反斜杠、引号与换行，避免破坏 Lua 语法
		escaped := strings.ReplaceAll(val, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		escaped = strings.ReplaceAll(escaped, "\r", `\r`)
		escaped = strings.ReplaceAll(escaped, "\n", `\n`)
		escaped = strings.ReplaceAll(escaped, "\t", `\t`)
		return `"` + escaped + `"`
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	default:
		// 复杂结构退化为 JSON 字面量，多数 mod_config 不会走到这里
		b, _ := json.Marshal(val)
		return string(b)
	}
}

// String 渲染回 modoverrides.lua。
func (o *Overrides) String() string {
	var sb strings.Builder
	sb.WriteString("return {\n")
	sb.WriteString("    -- 由 dst-windows 自动生成，请勿手工编辑\n")
	for i, id := range o.Order {
		enabled := o.Enabled[id]
		sb.WriteString(fmt.Sprintf("    [\"%s\"] = {\n", id))
		sb.WriteString(fmt.Sprintf("        enabled = %s", formatLuaValue(enabled)))

		if p, ok := o.Priority[id]; ok {
			sb.WriteString(fmt.Sprintf(",\n        priority = %d", p))
		}

		if cfg, ok := o.Config[id]; ok && len(cfg) > 0 {
			sb.WriteString(",\n        configuration_options = {\n")
			keys := make([]string, 0, len(cfg))
			for k := range cfg {
				keys = append(keys, k)
			}
			sort.Strings(keys) // 稳定输出，便于 diff 与版本管理
			for j, k := range keys {
				comma := ","
				if j == len(keys)-1 {
					comma = ""
				}
				sb.WriteString(fmt.Sprintf("            %s = %s%s\n", k, formatLuaValue(cfg[k]), comma))
			}
			sb.WriteString("        }")
		}
		sb.WriteString(fmt.Sprintf(",\n    }%s\n", commaIfNotLast(i, len(o.Order))))
	}
	sb.WriteString("}\n")
	return sb.String()
}

func commaIfNotLast(i, total int) string {
	if i < total-1 {
		return ","
	}
	return ""
}

// stripLuaComments 移除 Lua 单行注释，避免注释中的 key = value 被误解析。
func stripLuaComments(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, l := range lines {
		if idx := strings.Index(l, "--"); idx >= 0 {
			// 保留缩进，移除注释文本
			l = l[:idx]
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func stripBOM(s string) string {
	return strings.TrimPrefix(s, "\xEF\xBB\xBF")
}

// Manager 管理模组目录与 overrides 文件。
//
// 涉及的路径分两类，务必区分：
//   - 存档侧：modoverrides.lua 位于 <root>/<confDir>/Cluster_N/<shard>/，
//     每个启用中的分片各一份（数量不限），启用/禁用需同步写入全部分片
//   - 游戏侧：模组实体在游戏安装目录，非 UGC 在 <game>/mods，
//     工坊模组（UGC）在 ugcDir —— 这是一个**跨房间共享**的目录，
//     由启动参数 -ugc_directory 指给服务器，所有房间与分片读同一份。
//     默认的按分片隔离布局（ugc_mods/<cluster>/<shard>）会让同一个模组
//     存 N 份、换房间还得搬文件，因此面板统一走共享布局。
type Manager struct {
	clusterDir string   // <root>/<confDir>/Cluster_N
	shards     []string // 启用中的分片名（数量不限）
	gameDir    string   // 游戏安装目录
	modsDir    string   // <game>/mods（非 UGC 模组 + mods_setup.lua）
	ugcDir     string   // 共享工坊模组目录（-ugc_directory 的值）
	setupLua   string   // <game>/mods/dedicated_server_mods_setup.lua
}

// NewManager 创建模组管理器。
// clusterDir 为集群存档目录，gameDir 为游戏安装目录（bin 的上一级），
// ugcDir 为跨房间共享的工坊模组目录（对应服务器的 -ugc_directory）。
func NewManager(clusterDir, gameDir, ugcDir string, shards []string) *Manager {
	return &Manager{
		clusterDir: clusterDir,
		shards:     shards,
		gameDir:    gameDir,
		modsDir:    filepath.Join(gameDir, "mods"),
		ugcDir:     ugcDir,
		setupLua:   filepath.Join(gameDir, "mods", "dedicated_server_mods_setup.lua"),
	}
}

// ModsDir 返回非 UGC 模组目录。
func (m *Manager) ModsDir() string { return m.modsDir }

// overridesPaths 返回所有分片的 modoverrides.lua 路径。
func (m *Manager) overridesPaths() []string {
	out := make([]string, 0, len(m.shards))
	for _, s := range m.shards {
		out = append(out, filepath.Join(m.clusterDir, s, "modoverrides.lua"))
	}
	return out
}

// LoadOverrides 加载 overrides 文件（以第一个分片为准）。
// 正常由本面板写入的文件各分片内容一致，读取任一份即可。
func (m *Manager) LoadOverrides() (*Overrides, error) {
	paths := m.overridesPaths()
	if len(paths) == 0 {
		return NewOverrides(), nil
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		if os.IsNotExist(err) {
			return NewOverrides(), nil
		}
		return nil, err
	}
	return ParseOverrides(string(data)), nil
}

// SaveOverrides 保存 overrides 到所有分片。
// 必须写全部分片：只写 Master 会导致洞穴侧模组配置不一致。
//
// 刻意**不**在这里同步 dedicated_server_mods_setup.lua：
// 那是整个服务器共享一份的安装级文件，必须写「所有房间启用模组的并集」。
// 只按当前房间的视角写会覆盖掉别的房间要用的模组（见 WriteSetupLua）。
func (m *Manager) SaveOverrides(o *Overrides) error {
	content := []byte(o.String())
	for _, p := range m.overridesPaths() {
		if err := config.WriteFileAtomic(p, content); err != nil {
			return err
		}
	}
	return nil
}

// EnabledWorkshopIDs 返回启用中的工坊模组 ID（去掉 workshop- 前缀，升序）。
// 下载清单与非工坊模组无关：ServerModSetup 只认创意工坊 ID。
func (o *Overrides) EnabledWorkshopIDs() []string {
	var ids []string
	for _, id := range o.Order {
		if !o.Enabled[id] || !strings.HasPrefix(id, "workshop-") {
			continue
		}
		ids = append(ids, strings.TrimPrefix(id, "workshop-"))
	}
	sort.Strings(ids)
	return ids
}

// WriteSetupLua 重写 dedicated_server_mods_setup.lua。
//
// 该文件是**安装级**的（整个服务器只有一份），服务器开服时会按它下载缺失的模组，
// 因此内容必须是所有房间启用模组的并集。按单个房间写会互相覆盖：
// B 房间保存配置会把 A 房间要用的模组从清单里抹掉。
// 传入空列表等于清空清单——这同样是合法状态（谁都没启用工坊模组）。
func (m *Manager) WriteSetupLua(ids []string) error {
	// 游戏尚未安装时跳过，避免在无意义的路径上创建文件
	if !dirExists(m.gameDir) {
		return nil
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)

	var sb strings.Builder
	sb.WriteString("-- 由 dst-windows 自动生成，请勿手工编辑\n")
	sb.WriteString("-- 内容是所有房间启用模组的并集；DST 只会下载这里声明过的工坊模组\n")
	for _, id := range sorted {
		sb.WriteString(fmt.Sprintf("ServerModSetup(\"%s\")\n", id))
	}
	return config.WriteFileAtomic(m.setupLua, []byte(sb.String()))
}

// MissingMods 返回已启用但本地不可用的工坊模组 ID。
//
// 服务器以 -skip_update_server_mods 启动时不会自己补模组，
// 所以启动前必须用这份清单确认「要加载的都已经在本地」。
//
// 「不可用」有两种，处理方式都是重新走一次引擎下载：
//   - 没有实体目录（从未下载）
//   - 有目录但 Steam 没在 acf 里登记（手工拷贝进来的），引擎会静默忽略
//
// 客户端模组不参与统计：引擎在专用服务器上本来就会过滤掉它们。
// 只统计 workshop- 前缀的条目：本地模组（目录名形式）无法下载，
// 只能由用户手工放进 mods 目录，不能因为它们缺失而拦住启动。
func (m *Manager) MissingMods() ([]string, error) {
	missing, unregistered, err := m.UnusableMods()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(missing)+len(unregistered))
	out = append(out, missing...)
	out = append(out, unregistered...)
	sort.Strings(out)
	return out, nil
}

// UnusableMods 把「已启用、但服务器启动后不会生效」的工坊模组分成两类返回：
//
//	missing      本地没有实体目录
//	unregistered 有目录但 Steam 没登记（引擎只枚举 SteamUGC 认得的物品）
//
// 这个区分是必须的，两类都指向同一个修法（重新下载），但提示语不同：
// 用户看到「未下载」会去点下载；看到「未登记」才会明白手工拷贝为何无效。
//
// 实测背景（2026-10）：ugc 目录里 26 个模组目录只有 17 个登记在
// appworkshop_322330.acf，未登记的 9 个里被启用的 2 个在 server_log 中
// 完全没有加载记录，也没有任何报错行——只有按 acf 对照才能定位。
func (m *Manager) UnusableMods() (missing, unregistered []string, err error) {
	o, err := m.LoadOverrides()
	if err != nil {
		return nil, nil, err
	}
	installed, err := m.InstalledMods()
	if err != nil {
		return nil, nil, err
	}
	registered, checkReg := m.RegisteredMods()

	for _, id := range o.Order {
		if !o.Enabled[id] || !strings.HasPrefix(id, "workshop-") {
			continue
		}
		// 客户端专属模组：引擎在专用服务器上不加载，缺了也不算故障
		if m.IsClientOnly(id) {
			continue
		}
		if !installed[id] {
			missing = append(missing, id)
			continue
		}
		if checkReg && !registered[id] {
			unregistered = append(unregistered, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(unregistered)
	return missing, unregistered, nil
}

// RegisteredMods 返回 Steam 已登记在 acf 里的工坊模组（键为 workshop-<数字>）。
//
// 第二个返回值为 false 表示「无法判断」，调用方必须放弃登记校验：
// 未配置共享目录、acf 读取或解析失败时，不能把所有模组都判成未登记。
// acf 文件不存在（一个工坊模组都没下过）返回空表 + true——那是明确状态。
func (m *Manager) RegisteredMods() (map[string]bool, bool) {
	if m.ugcDir == "" {
		return nil, false
	}
	items, err := workshop.LoadInstalled(m.ugcDir)
	if err != nil {
		return nil, false
	}
	out := make(map[string]bool, len(items))
	for id := range items {
		out["workshop-"+id] = true
	}
	return out, true
}

// EnabledDownloadIDs 返回需要写进 dedicated_server_mods_setup.lua 的工坊 ID
// （纯数字、升序）。
//
// 客户端专属模组被刻意排除：服务器从不加载它们，写进下载清单只会白占硬盘；
// 玩家在自己的客户端订阅启用即可。
func (m *Manager) EnabledDownloadIDs() ([]string, error) {
	o, err := m.LoadOverrides()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(o.Order))
	for _, id := range o.Order {
		if !o.Enabled[id] || !strings.HasPrefix(id, "workshop-") {
			continue
		}
		if m.IsClientOnly(id) {
			continue
		}
		ids = append(ids, strings.TrimPrefix(id, "workshop-"))
	}
	sort.Strings(ids)
	return ids, nil
}

// EnsureOverrides 保证每个启用中的分片都有一份 modoverrides.lua。
//
// 分片是后加的（房间页里加世界），而 modoverrides.lua 只在用户改动模组配置时
// 才会被整体重写——新分片于是长期缺这份文件，启动后加载零个模组，
// 表现为「地表有模组、新加的世界没有」。
//
// 补齐内容取第一个存在的分片文件；全都没有时写一份空表。
// 已存在的文件一律不覆盖（那是用户配置的唯一事实来源）。
func (m *Manager) EnsureOverrides() error {
	paths := m.overridesPaths()
	if len(paths) == 0 {
		return nil
	}
	// 房间还没生成到磁盘时不要凭空造目录（房间列表可能残留已删存档的房间）
	if !dirExists(filepath.Dir(paths[0])) {
		return nil
	}
	content := []byte(NewOverrides().String())
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err == nil {
			content = data
			break
		}
		if !os.IsNotExist(err) {
			return err
		}
	}
	for _, p := range paths {
		if fileExists(p) {
			continue
		}
		if err := config.WriteFileAtomic(p, content); err != nil {
			return err
		}
	}
	return nil
}

// 模组能力标志（modinfo.lua 顶层字段）。
//
// client_only_mod     只影响客户端（UI、提示类），专用服务器从不加载它
// all_clients_require_mod 客户端不装就进不来/版本不匹配，服务器会下发配置
//
// 引擎侧依据：scripts/mods.lua 的 GetEnabledServerModNames() 用
// `if not modinfo.client_only_mod` 过滤；GetEnabledServerModsConfigData()
// 只对 all_clients_require_mod 的模组下发配置。
var (
	clientOnlyRe = regexp.MustCompile(`(?m)^\s*client_only_mod\s*=\s*(true|false)`)
	allClientsRe = regexp.MustCompile(`(?m)^\s*all_clients_require_mod\s*=\s*(true|false)`)
)

// IsClientOnly 判断模组是否只在客户端起作用。
// 读不到 modinfo.lua 时按「否」处理：宁可多下载，也不误判成客户端模组而漏装。
func (m *Manager) IsClientOnly(id string) bool {
	clientOnly, _ := m.ModFlags(id)
	return clientOnly
}

// ModFlags 读取 modinfo.lua 里的能力标志。
func (m *Manager) ModFlags(id string) (clientOnly, allClientsRequire bool) {
	dir := m.findModDir(id)
	if dir == "" {
		return false, false
	}
	data, err := os.ReadFile(filepath.Join(dir, "modinfo.lua"))
	if err != nil {
		return false, false
	}
	text := string(data)
	return matchBool(clientOnlyRe, text), matchBool(allClientsRe, text)
}

// matchBool 取正则首个捕获组的布尔值，没匹配到按 false。
func matchBool(re *regexp.Regexp, text string) bool {
	m := re.FindStringSubmatch(text)
	return len(m) == 2 && m[1] == "true"
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// InstalledMods 扫描本地已下载的模组。
// 返回 map[modID]true，modID 统一为 workshop-<数字> 或本地目录名。
func (m *Manager) InstalledMods() (map[string]bool, error) {
	out := make(map[string]bool)

	// 非 UGC：<game>/mods/<name>
	if entries, err := os.ReadDir(m.modsDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			switch {
			case strings.HasPrefix(name, "workshop-"):
				out[name] = true
			case strings.HasPrefix(name, "workshop_"):
				out["workshop-"+strings.TrimPrefix(name, "workshop_")] = true
			default:
				// 自制/本地模组直接用目录名
				out[name] = true
			}
		}
	}

	// UGC（共享布局）：服务器写入的是 <ugcDir>/content/322330/<id>
	for _, base := range []string{
		filepath.Join(m.ugcDir, "content", "322330"),
		// 兼容 SteamCMD 原始下载布局（steamapps/workshop/...）
		filepath.Join(m.ugcDir, "steamapps", "workshop", "content", "322330"),
	} {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			// 以 modinfo.lua 为准：下载中断留下的空壳目录不算已安装，
			// 引擎同样认不出它（与 targetModInstalled 的判据保持一致）
			if e.IsDir() && fileExists(filepath.Join(base, e.Name(), "modinfo.lua")) {
				out["workshop-"+e.Name()] = true
			}
		}
	}

	return out, nil
}

// findModDir 定位某个模组的实体目录，找不到返回空串。
// 依次尝试已知布局，最后做限深搜索兜底（兼容手工安装的目录结构）。
func (m *Manager) findModDir(id string) string {
	num := strings.TrimPrefix(id, "workshop-")
	cands := []string{
		// 共享 UGC 布局（服务器 -ugc_directory 指向的目录）
		filepath.Join(m.ugcDir, "content", "322330", num),
		filepath.Join(m.ugcDir, "steamapps", "workshop", "content", "322330", num),
		filepath.Join(m.ugcDir, num),
		// 非 UGC：<game>/mods/
		filepath.Join(m.modsDir, "workshop-"+num),
		filepath.Join(m.modsDir, "workshop_"+num),
		filepath.Join(m.modsDir, id),
		filepath.Join(m.modsDir, num),
	}
	for _, c := range cands {
		if fileExists(filepath.Join(c, "modinfo.lua")) {
			return c
		}
	}

	for _, root := range []string{m.modsDir, m.ugcDir} {
		if !dirExists(root) {
			continue
		}
		if p := searchModDir(root, id, num, 6); p != "" {
			return p
		}
	}
	return ""
}

// searchModDir 在 root 下限深搜索名字匹配且含 modinfo.lua 的目录。
func searchModDir(root, id, num string, maxDepth int) string {
	found := ""
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if !d.IsDir() || path == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		// 超过深度限制就不再往下钻，避免在巨大的 ugc 目录里遍历过久
		if strings.Count(filepath.ToSlash(rel), "/") > maxDepth {
			return fs.SkipDir
		}
		name := d.Name()
		if name == "workshop-"+num || name == "workshop_"+num || name == num || name == id {
			if fileExists(filepath.Join(path, "modinfo.lua")) {
				found = path
			}
		}
		return nil
	})
	return found
}

// modInfoNameRe 匹配顶层的 name = 赋值行（捕获值部分）。
var modInfoNameRe = regexp.MustCompile(`^name\s*=\s*(.+?)\s*$`)

// ModInfo 读取一个模组的 modinfo.lua 元信息（面板目前只展示名字）。
//
// modinfo 的写法差异极大，名字解析必须覆盖三种常见形态：
//
//	name = "Simple Health Bar DST"                    字符串字面量
//	name = L and "Show Me" or "Show Me (中文)"         双语表达式（中文 mod 惯用）
//	name = ChooseTranslationTable({ zh = "中文名" })    翻译表
//
// 并且绝不能全局搜第一个 name = "..."：configuration_options 里每个配置项
// 都有自己的 name 字段，抓到就会把配置项名当成模组名——
// 棱镜、神话人物等 mod 曾因此被显示成 "Title" / "language_switch"。
// 所以先摘掉 configuration_options 块，再逐行找顶层的 name 赋值。
func (m *Manager) ModInfo(id string) (name, desc string) {
	dir := m.findModDir(id)
	if dir == "" {
		return id, ""
	}

	data, err := os.ReadFile(filepath.Join(dir, "modinfo.lua"))
	if err != nil {
		return id, ""
	}

	name = extractModInfoName(string(data))
	// mod 作者常在名字里放自己图标字体的私用区字形（如 U+F000A），
	// 任何系统字体都没有，界面上是豆腐块——剥掉
	name = textutil.Clean(name)
	if name == "" {
		// modinfo 里确实没写名字（或写法太怪解析不出），
		// 退回模组 ID，至少保证列表里能对上号
		name = id
	}
	return name, ""
}

// extractModInfoName 从 modinfo.lua 文本中提取模组名，解析不出返回空串。
func extractModInfoName(text string) string {
	locals := resolveLocalTables(text)
	// configuration_options 里每个配置项都有 name 字段，
	// 必须把整个块摘掉，否则会抓到配置项的名字
	if a, b := findFieldBlock(text, "configuration_options"); a >= 0 && b > a {
		text = text[:a] + text[b+1:]
	}

	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		// 整行注释直接跳过：不少 mod 在注释里给出台名写法示例
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		mm := modInfoNameRe.FindStringSubmatch(line)
		if mm == nil {
			continue
		}
		if name := modInfoValue(mm[1]); name != "" {
			return name
		}
		// 名字引用本地翻译表变量：name = text.MOD_NAME
		if name := resolveTableField(mm[1], locals); name != "" {
			return name
		}
	}

	// 兜底：压缩成一行的 modinfo 可能把名字写在表字段里，
	// 例如 local N=K and{name="灵界人物·萧火火",...}or{...}
	// 再通过 name,description,author=N.name,... 赋给全局变量，
	// 行首没有 name = 的写法，逐行匹配抓不到。
	return findNameFieldInTable(text)
}

// findNameFieldInTable 在代码中（跳过字符串与注释）查找 name = 赋值，
// 返回第一个能解析出名字的值。configuration_options 块已在上层摘除。
func findNameFieldInTable(text string) string {
	pos := 0
	for {
		idx := findWordOutside(text, "name", pos)
		if idx < 0 {
			return ""
		}
		pos = idx + len("name")
		j := pos
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j >= len(text) || text[j] != '=' || (j+1 < len(text) && text[j+1] == '=') {
			continue
		}
		expr := takeLuaExprPrefix(text[j+1:])
		if name := modInfoValue(expr); name != "" {
			return name
		}
	}
}

// takeLuaExprPrefix 从表达式开头截取一个完整的值表达式，
// 避免把同一行后续的 description 等字段一起吞进来。
func takeLuaExprPrefix(s string) string {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return ""
	}
	if s[0] == '"' || s[0] == '\'' {
		quote := s[0]
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == quote {
				return s[:i+1]
			}
		}
		return s
	}
	depth := 0
	inStr := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = true
			quote = c
		case '(', '{', '[':
			depth++
		case ')', '}', ']':
			if depth == 0 {
				return strings.TrimSpace(s[:i])
			}
			depth--
		case ',', ';', '\n':
			if depth == 0 {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

// modInfoValue 解析 name 赋值的右侧内容。
//
// 真实世界的 modinfo 有两种极端写法，取值策略必须同时照顾：
//   - 值以字符串开头：压缩成一行的 modinfo（name 后面同一行还跟着
//     version/description 等其它赋值），取**第一个**字符串才是名字；
//   - 双语表达式（L and "English" or "中文"）：优先取**含中文**的那个串，
//     没有中文时取最后一个兜底串。
func modInfoValue(expr string) string {
	expr = stripLuaTrailingComment(expr)
	expr = strings.TrimSpace(expr)
	expr = strings.TrimSuffix(expr, ",")
	strs := luaStringsIn(expr)
	if len(strs) == 0 {
		return ""
	}

	if len(expr) > 0 && (expr[0] == '"' || expr[0] == '\'') {
		return strings.TrimSpace(strs[0])
	}
	for _, s := range strs {
		if containsCJK(s) {
			return strings.TrimSpace(s)
		}
	}
	return strings.TrimSpace(strs[len(strs)-1])
}

// containsCJK 判断字符串是否含中日韩字符。
// 双语 mod 的名字表达式里，含中文的那个串通常就是面板用户想要的名字。
func containsCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// stripLuaTrailingComment 去掉行尾注释（-- 及其后内容），保留字符串字面量。
func stripLuaTrailingComment(s string) string {
	inStr := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				inStr = false
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = true
			quote = c
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				return s[:i]
			}
		}
	}
	return s
}

// luaStringsIn 按出现顺序提取表达式里的字符串字面量。
func luaStringsIn(s string) []string {
	var out []string
	inStr := false
	var quote byte
	start := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				out = append(out, unescapeLuaString(s[start:i]))
				inStr = false
			}
			continue
		}
		if c == '"' || c == '\'' {
			inStr = true
			quote = c
			start = i + 1
		}
	}
	return out
}

// ConfigSchema 解析 modinfo.lua 中的 configuration_options 定义。
// 这是 mod 作者声明的可配置项清单，用于在 Web 面板上自动渲染表单。
type ConfigOption struct {
	Name        string        `json:"name"`
	Label       string        `json:"label"`
	Type        string        `json:"type"` // string / number / boolean / select
	Default     string        `json:"default"`
	Options     []interface{} `json:"options,omitempty"` // type=select 时的候选值（保留原始字面量类型）
	Description string        `json:"description"`
	Min         string        `json:"min,omitempty"`
	Max         string        `json:"max,omitempty"`
}

type configOptionBlock struct {
	Name        string
	Label       string
	Type        string
	Default     string
	Options     []interface{}
	Description string
	Min         string
	Max         string
}

// ConfigSchema 解析模组声明的配置项。
func (m *Manager) ConfigSchema(id string) ([]ConfigOption, error) {
	dir := m.findModDir(id)
	if dir == "" {
		return nil, fmt.Errorf("未找到模组目录: %s（该模组可能尚未下载）", id)
	}
	data, err := os.ReadFile(filepath.Join(dir, "modinfo.lua"))
	if err != nil {
		return nil, fmt.Errorf("读取 modinfo 失败: %w", err)
	}

	// 截取 configuration_options = { ... } 块，用括号配对定位结束位置。
	// 赋值右边可能是 `L and { ... }` 这类表达式，不能要求 `= {` 紧邻。
	text := string(data)
	start, end := findFieldBlock(text, "configuration_options")
	if start < 0 {
		return nil, nil // 该模组无配置项
	}
	if end < 0 {
		return nil, fmt.Errorf("configuration_options 块未闭合，modinfo.lua 可能损坏")
	}

	block := text[start : end+1]
	locals := resolveLocalTables(text)
	// 每个配置项是一个独立表，按 depth=1 的边界切分。
	// 但部分 mod 会用辅助函数生成配置项（如 N("name","zh",...)），
	// 需要结合函数定义还原成表格后再解析。
	var out []ConfigOption
	for _, item := range splitLuaTables(block[1 : len(block)-1]) {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		var opt ConfigOption
		hasOpt := false
		if item[0] == '{' {
			opt = parseConfigOptionWithLocals(item, locals)
			hasOpt = opt.Name != ""
		} else {
			opt, hasOpt = parseHelperConfigOption(text, item)
			if !hasOpt {
				// 兼容 `L and { ... } or { ... }` 这类三元表达式：
				// 取表达式里包含中文的那张表（面板按中文环境展示），
				// 都没有中文时退回第一张表。
				if tables := topLevelBraceBlocks(item); len(tables) > 0 {
					var fallback ConfigOption
					found := false
					for _, tb := range tables {
						cand := parseConfigOptionWithLocals(tb, locals)
						if cand.Name == "" {
							continue
						}
						if fallback.Name == "" {
							fallback = cand
						}
						if containsCJK(cand.Label) || containsCJK(cand.Description) {
							opt, hasOpt = cand, true
							found = true
							break
						}
					}
					if !found && fallback.Name != "" {
						opt, hasOpt = fallback, true
					}
				}
			}
		}
		if hasOpt && opt.Name != "" {
			out = append(out, opt)
		}
	}
	return out, nil
}

// topLevelBraceBlocks 取出表达式里互不嵌套的 {...} 表文本（含大括号）。
func topLevelBraceBlocks(s string) []string {
	var out []string
	depth := 0
	start := -1
	for i := 0; i < len(s); i++ {
		if next, ok := skipLuaTrivia(s, i); ok {
			i = next - 1
			continue
		}
		switch s[i] {
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					out = append(out, s[start:i+1])
					start = -1
				}
			}
		}
	}
	return out
}

// splitLuaTables 按顶层逗号或分号切分多个 Lua 项。
// 需要同时跟踪大括号、小括号和方括号：函数调用参数里的逗号
// （如 f("中文","English")）不能被当成顶层分隔符；
// 字符串与注释里的括号、分隔符也要整段跳过。
func splitLuaTables(s string) []string {
	var out []string
	depth := 0
	start := 0

	for i := 0; i < len(s); i++ {
		if next, ok := skipLuaTrivia(s, i); ok {
			i = next - 1
			continue
		}
		switch s[i] {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			if depth > 0 {
				depth--
			}
		case ',', ';':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// parseConfigOption 解析单个配置项定义的键值。
//
// 注意 DST 的 modinfo 里 default/min/max 既可能是字符串也可能是裸字面量
// （default = 3 / default = true），options 既可能是字符串数组也可能是
// {description=..., data=...} 的表数组，因此不能只按字符串匹配。
func parseConfigOption(s string) ConfigOption {
	return parseConfigOptionWithLocals(s, nil)
}

// parseConfigOptionWithLocals 同 parseConfigOption，额外解析
// label = text.XXX 这类引用 modinfo 本地翻译表的字段。
func parseConfigOptionWithLocals(s string, locals map[string]map[string]string) ConfigOption {
	block := configOptionBlock{}

	// 先把 options 块整体摘出去。否则 options 里每个候选项的
	// description = "简单" 会被当成配置项自身的 description。
	scalar := s
	if optBody := extractBraceBlock(s, "options"); optBody != "" {
		if a, b := braceBlockRange(s, "options"); a >= 0 {
			scalar = s[:a] + s[b+1:]
		}
		block.Options = extractOptions(optBody)
	}

	// 字符串字面量，用 \b 防止 label_name 命中 name
	str := func(field string) string {
		re := regexp.MustCompile(`\b` + field + `\s*=\s*(?:"([^"]*)"|'([^']*)')`)
		if m := re.FindStringSubmatch(scalar); m != nil {
			if m[1] != "" {
				return m[1]
			}
			return m[2]
		}
		if locals != nil {
			vre := regexp.MustCompile(`\b` + field + `\s*=\s*([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?)`)
			if m := vre.FindStringSubmatch(scalar); m != nil {
				if v := resolveTableField(m[1], locals); v != "" {
					return v
				}
			}
		}
		return ""
	}
	// 任意字面量：先字符串，再数字/布尔
	lit := func(field string) string {
		if v := str(field); v != "" {
			return v
		}
		re := regexp.MustCompile(`\b` + field + `\s*=\s*(-?[0-9.]+|true|false)`)
		if m := re.FindStringSubmatch(scalar); m != nil {
			return m[1]
		}
		return ""
	}

	block.Name = str("name")
	block.Label = str("label")
	block.Type = str("type")
	block.Default = lit("default")
	block.Description = str("description")
	if block.Description == "" {
		// 不少 mod 用 hover 表示配置项说明
		block.Description = str("hover")
	}
	block.Min = lit("min")
	block.Max = lit("max")

	return ConfigOption{
		Name:        block.Name,
		Label:       block.Label,
		Type:        block.Type,
		Default:     block.Default,
		Options:     block.Options,
		Description: block.Description,
		Min:         block.Min,
		Max:         block.Max,
	}
}

// braceBlockRange 返回 field 之后第一个 {...} 的起止下标（含大括号）。
// 找不到返回 -1, -1。
func braceBlockRange(s, field string) (int, int) {
	open := findKeyBlock(s, field)
	if open < 0 {
		// 退一步：field 后可能不是 "= {" 形式，直接找首个左括号
		idx := strings.Index(s, field)
		if idx < 0 {
			return -1, -1
		}
		rel := strings.Index(s[idx:], "{")
		if rel < 0 {
			return -1, -1
		}
		open = idx + rel
	}
	closeIdx := matchBrace(s, open)
	if closeIdx < 0 {
		return -1, -1
	}
	return open, closeIdx
}

// extractBraceBlock 定位 field 之后第一个 {...}，返回其配对内容（不含最外层大括号）。
func extractBraceBlock(s, field string) string {
	a, b := braceBlockRange(s, field)
	if a < 0 || b <= a {
		return ""
	}
	return s[a+1 : b]
}

// extractOptions 抽取配置项的可选值。
// DST 有两种写法：
//
//	options = {"Easy", "Hard"}
//	options = {{description = "Easy", data = 1}, {description = "Hard", data = 2}}
//
// 配置下发需要的是 data，因此优先取 data，取不到再退回字符串数组。
// 返回值必须保留 Lua 字面量的原始类型：data = 0 要写成数字 0，
// data = false 要写成布尔 false；若统一转成字符串写入 modoverrides.lua，
// 模组里 `if config then` 会把字符串 "false" 判为真，取反类开关直接失效。
func extractOptions(body string) []interface{} {
	items := splitLuaTables(body)
	var out []interface{}
	hasData := false
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || !strings.HasPrefix(item, "{") {
			continue
		}
		closeIdx := matchBrace(item, 0)
		if closeIdx < 0 {
			continue
		}
		kv := parseTopLevelKV(item[1:closeIdx])
		if v, ok := kv["data"]; ok && v != nil {
			out = append(out, v)
			hasData = true
		}
	}
	if hasData {
		return out
	}

	// 普通数组写法：逐项按 Lua 字面量解析，保留数字/布尔类型
	out = nil
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || strings.HasPrefix(item, "{") {
			continue
		}
		if v := parseLuaValue(item); v != nil {
			out = append(out, v)
		}
	}
	if len(out) > 0 {
		return out
	}

	// 表数组里没写 data 时退回抽取字符串（如只写了 description）
	for _, s := range luaStringsIn(body) {
		out = append(out, s)
	}
	return out
}

// SetEnabled 启用或禁用一个模组。
// 注意：改完必须重启服务器才生效，DST 不支持热加载模组。
func (m *Manager) SetEnabled(id string, enabled bool) error {
	o, err := m.LoadOverrides()
	if err != nil {
		return err
	}
	if _, ok := o.Enabled[id]; !ok {
		o.Order = append(o.Order, id)
	}
	o.Enabled[id] = enabled
	return m.SaveOverrides(o)
}

// SetConfig 设置模组某个配置项的值。
func (m *Manager) SetConfig(id, key string, value interface{}) error {
	o, err := m.LoadOverrides()
	if err != nil {
		return err
	}
	if _, ok := o.Enabled[id]; !ok {
		// 未在 overrides 中出现过的模组，启用时才写入
		o.Order = append(o.Order, id)
		o.Enabled[id] = true
	}
	if o.Config[id] == nil {
		o.Config[id] = make(map[string]interface{})
	}
	o.Config[id][key] = value
	return m.SaveOverrides(o)
}

// DeleteMod 删除本地模组目录，并从 overrides 中移除。
//
// 注意：模组实体是跨房间共享的，删除会同时影响其它房间——
// 调用方（Web 层 / 前端确认框）必须把这一点明确告知用户。
func (m *Manager) DeleteMod(id string) error {
	// 模组已不在本地时也允许清理 overrides 中的残留记录
	if dir := m.findModDir(id); dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("删除模组目录失败: %w", err)
		}
	}

	o, err := m.LoadOverrides()
	if err != nil {
		return err
	}
	for i, existing := range o.Order {
		if existing == id {
			o.Order = append(o.Order[:i], o.Order[i+1:]...)
			break
		}
	}
	delete(o.Enabled, id)
	delete(o.Config, id)
	delete(o.Priority, id)
	return m.SaveOverrides(o)
}
