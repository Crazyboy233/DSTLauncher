package modmgr

import (
	"strconv"
	"strings"
)

// 这里处理「用函数生成 configuration_options」的 modinfo。
//
// 部分 mod（例如灵界系列）会把 modinfo 压缩成一行，并把配置项写成
// helper 函数调用：
//
//	local function N(k,X,D,C,N)if X then return{name=k,label=D or"",...}end end
//	local function t(k)return{name="Title",label=k or"",...}end
//	configuration_options={N("language","zh",f("选择语言","Language"),...);...}
//
// 这类文本按普通 Lua 表解析只能拿到函数调用名，拿不到任何配置项。
// 这里做一个极小的求值器：只支持这类 builder 函数用到的表达式
// （字面量、表、参数绑定、and/or、helper 调用），解析失败就安全跳过。

// luaTableLit 保存尚未展开的 Lua 表字面量内容（不含最外层大括号）。
type luaTableLit struct {
	body string
}

type luaHelperFunc struct {
	params []string
	body   string
}

// parseHelperConfigOption 尝试把一个 configuration_options 里的
// 函数调用项（如 N("language",...)）还原成配置项。
func parseHelperConfigOption(modinfoText, item string) (ConfigOption, bool) {
	name, argsText, ok := splitCallExpr(item)
	if !ok {
		return ConfigOption{}, false
	}
	def := findLuaFunc(modinfoText, name)
	if def == nil {
		return ConfigOption{}, false
	}
	rawArgs := splitLuaTables(argsText)
	if len(rawArgs) == 1 && strings.TrimSpace(rawArgs[0]) == "" {
		rawArgs = nil
	}
	vals := make([]interface{}, len(rawArgs))
	for i, a := range rawArgs {
		vals[i] = evalHelperExpr(a, nil, modinfoText)
	}
	res := callLuaHelper(def, vals, modinfoText)
	lit, ok := res.(luaTableLit)
	if !ok {
		return ConfigOption{}, false
	}

	bindings := make(map[string]interface{}, len(def.params))
	for i, p := range def.params {
		if i < len(vals) {
			bindings[p] = vals[i]
		}
	}
	fields := topLevelFieldsRaw(lit.body)
	get := func(field string) interface{} {
		raw, ok := fields[field]
		if !ok {
			return nil
		}
		return evalHelperExpr(raw, bindings, modinfoText)
	}

	opt := ConfigOption{
		Name:        luaValueString(get("name")),
		Label:       luaValueString(get("label")),
		Type:        luaValueString(get("type")),
		Default:     luaValueString(get("default")),
		Description: luaValueString(get("description")),
		Min:         luaValueString(get("min")),
		Max:         luaValueString(get("max")),
	}
	if opt.Description == "" {
		opt.Description = luaValueString(get("hover"))
	}
	if optv := get("options"); optv != nil {
		if tl, ok := optv.(luaTableLit); ok {
			opt.Options = extractOptions(tl.body)
		}
	}
	if opt.Name == "" {
		return ConfigOption{}, false
	}
	return opt, true
}

func luaValueString(v interface{}) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

// callLuaHelper 绑定参数并执行 helper 函数体。
func callLuaHelper(def *luaHelperFunc, args []interface{}, text string) interface{} {
	bindings := make(map[string]interface{}, len(def.params))
	for i, p := range def.params {
		if i < len(args) {
			bindings[p] = args[i]
		}
	}
	res := evalHelperBody(def.body, bindings, text)
	// 双语选择器（如 f("中文","English")）：面板按中文环境展示，
	// 若函数结果不含中文但参数里有中文，优先取中文。
	if s, ok := res.(string); ok && !containsCJK(s) {
		for _, a := range args {
			if as, ok := a.(string); ok && containsCJK(as) {
				return as
			}
		}
	}
	return res
}

// evalHelperBody 执行 `[if 条件 then] return 表达式` 形式的函数体。
func evalHelperBody(body string, bindings map[string]interface{}, text string) interface{} {
	b := strings.TrimSpace(body)
	if strings.HasPrefix(b, "if") && (len(b) == 2 || !isLuaIdentByte(b[2])) {
		thenPos := findWordOutside(b, "then", 2)
		if thenPos < 0 {
			return nil
		}
		cond := strings.TrimSpace(b[2:thenPos])
		if !isLuaTruthy(evalHelperExpr(cond, bindings, text)) {
			return nil
		}
		b = strings.TrimSpace(b[thenPos+len("then"):])
	}
	retPos := findWordOutside(b, "return", 0)
	if retPos < 0 {
		return nil
	}
	expr := strings.TrimSpace(b[retPos+len("return"):])
	return evalHelperExpr(expr, bindings, text)
}

// evalHelperExpr 求值一个受限 Lua 表达式。
func evalHelperExpr(expr string, bindings map[string]interface{}, text string) interface{} {
	s := stripTrailingEnd(strings.TrimSpace(expr))
	if s == "" {
		return nil
	}
	// 去掉最外层配对括号
	if s[0] == '(' {
		if close := matchParen(s, 0); close == len(s)-1 {
			return evalHelperExpr(s[1:close], bindings, text)
		}
	}
	// or 的优先级最低，先按顶层 or 切分（短路求值）
	if idx, ok := findTopLevelWord(s, "or"); ok {
		if left := evalHelperExpr(s[:idx], bindings, text); isLuaTruthy(left) {
			return left
		}
		return evalHelperExpr(s[idx+2:], bindings, text)
	}
	if idx, ok := findTopLevelWord(s, "and"); ok {
		left := evalHelperExpr(s[:idx], bindings, text)
		if !isLuaTruthy(left) {
			return left
		}
		return evalHelperExpr(s[idx+3:], bindings, text)
	}
	if s[0] == '{' {
		close := matchBrace(s, 0)
		if close < 0 {
			return nil
		}
		return luaTableLit{body: s[1:close]}
	}
	if s[0] == '"' || s[0] == '\'' {
		if v, ok := parseLuaStringPrefix(s); ok {
			return v
		}
		return nil
	}
	switch s {
	case "true":
		return true
	case "false":
		return false
	case "nil":
		return nil
	}
	if n, ok := parseLeadingNumber(s); ok {
		return n
	}
	if isLuaIdentStart(s[0]) {
		j := 1
		for j < len(s) && isLuaIdentByte(s[j]) {
			j++
		}
		ident := s[:j]
		rest := strings.TrimSpace(s[j:])
		if strings.HasPrefix(rest, "(") {
			open := len(s) - len(rest)
			close := matchParen(s, open)
			if close > open {
				return evalHelperCall(text, ident, s[open+1:close])
			}
		}
		if v, ok := bindings[ident]; ok {
			return v
		}
		if ident == "locale" {
			return "zh"
		}
	}
	return nil
}

// evalHelperCall 执行一次 helper 函数调用。
func evalHelperCall(text, name, argsText string) interface{} {
	rawArgs := splitLuaTables(argsText)
	if len(rawArgs) == 1 && strings.TrimSpace(rawArgs[0]) == "" {
		rawArgs = nil
	}
	vals := make([]interface{}, len(rawArgs))
	for i, a := range rawArgs {
		vals[i] = evalHelperExpr(a, nil, text)
	}
	if def := findLuaFunc(text, name); def != nil {
		return callLuaHelper(def, vals, text)
	}
	// 未知函数：双语选择器，优先取含中文的字符串参数
	for _, v := range vals {
		if s, ok := v.(string); ok && containsCJK(s) {
			return s
		}
	}
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return nil
}

func isLuaTruthy(v interface{}) bool {
	if v == nil {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return true
}

func stripTrailingEnd(s string) string {
	if len(s) < 3 || !strings.HasSuffix(s, "end") {
		return s
	}
	if len(s) > 3 && isLuaIdentByte(s[len(s)-4]) {
		return s
	}
	return strings.TrimSpace(s[:len(s)-3])
}

func parseLuaStringPrefix(s string) (string, bool) {
	if s == "" || (s[0] != '"' && s[0] != '\'') {
		return "", false
	}
	quote := s[0]
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == quote {
			return unescapeLuaString(s[1:i]), true
		}
	}
	return "", false
}

func parseLeadingNumber(s string) (float64, bool) {
	j := 0
	if j < len(s) && (s[j] == '-' || s[j] == '+') {
		j++
	}
	digits := 0
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
		digits++
	}
	if j < len(s) && s[j] == '.' {
		j++
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
			digits++
		}
	}
	if digits == 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(s[:j], 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// topLevelFieldsRaw 解析 Lua 表体里顶层 key = value 的原始值文本。
func topLevelFieldsRaw(body string) map[string]string {
	out := map[string]string{}
	for _, item := range splitLuaTables(body) {
		item = strings.TrimSpace(item)
		if item == "" || item[0] == '{' {
			continue
		}
		eq := indexOutsideString(item, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(item[:eq])
		if !isLuaIdent(key) {
			continue
		}
		out[key] = strings.TrimSpace(item[eq+1:])
	}
	return out
}

// splitCallExpr 解析形如 `name(args...)` 的调用，返回函数名与参数原文。
func splitCallExpr(expr string) (name, args string, ok bool) {
	s := strings.TrimSpace(expr)
	j := 0
	if s == "" || !isLuaIdentStart(s[0]) {
		return "", "", false
	}
	for j < len(s) && isLuaIdentByte(s[j]) {
		j++
	}
	name = s[:j]
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= len(s) || s[j] != '(' {
		return "", "", false
	}
	close := matchParen(s, j)
	if close < 0 {
		return "", "", false
	}
	return name, s[j+1 : close], true
}

// findFieldBlock 定位 key 之后第一个顶层 {...} 块的起止下标（含大括号）。
// 定位 key 时跳过字符串与注释；允许 key 与 `{` 之间存在表达式（如 `L and {`）。
// 找不到 key 返回 -1,-1；找到 key 但括号未闭合返回 open,-1。
func findFieldBlock(text, key string) (int, int) {
	idx := findWordOutside(text, key, 0)
	if idx < 0 {
		return -1, -1
	}
	i := idx + len(key)
	for i < len(text) {
		if next, ok := skipLuaTrivia(text, i); ok {
			i = next
			continue
		}
		if text[i] == '{' {
			return i, matchBrace(text, i)
		}
		i++
	}
	return -1, -1
}

// findLuaFunc 在 modinfo 文本中查找 `function name(...)` 定义。
func findLuaFunc(text, name string) *luaHelperFunc {
	pos := 0
	for {
		idx := findWordOutside(text, "function", pos)
		if idx < 0 {
			return nil
		}
		pos = idx + len("function")
		j := pos
		for j < len(text) && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
			j++
		}
		start := j
		for j < len(text) && isLuaIdentByte(text[j]) {
			j++
		}
		if text[start:j] != name {
			continue
		}
		for j < len(text) && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
			j++
		}
		if j >= len(text) || text[j] != '(' {
			continue
		}
		close := matchParen(text, j)
		if close < 0 {
			continue
		}
		paramsRaw := splitLuaTables(text[j+1 : close])
		params := make([]string, 0, len(paramsRaw))
		for _, p := range paramsRaw {
			p = strings.TrimSpace(p)
			if p != "" {
				params = append(params, p)
			}
		}
		bodyStart := close + 1
		bodyEnd := findFuncEnd(text, bodyStart)
		if bodyEnd < 0 {
			continue
		}
		return &luaHelperFunc{params: params, body: text[bodyStart:bodyEnd]}
	}
}

// findFuncEnd 从函数体起始位置扫描，返回与函数配对的 end 下标。
func findFuncEnd(text string, start int) int {
	depth := 0
	i := start
	for i < len(text) {
		if next, ok := skipLuaTrivia(text, i); ok {
			i = next
			continue
		}
		if isLuaIdentStart(text[i]) {
			j := i + 1
			for j < len(text) && isLuaIdentByte(text[j]) {
				j++
			}
			switch text[i:j] {
			case "function", "if", "do", "repeat":
				depth++
			case "end", "until":
				if depth == 0 {
					return i
				}
				depth--
			}
			i = j
			continue
		}
		i++
	}
	return -1
}

// matchParen 返回与 s[open] 处 '(' 配对的 ')' 下标。
func matchParen(s string, open int) int {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return -1
	}
	depth := 0
	inStr := false
	var quote byte
	for i := open; i < len(s); i++ {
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
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// findWordOutside 在跳过字符串与注释的前提下查找完整标识符 word。
func findWordOutside(s, word string, from int) int {
	if from < 0 {
		from = 0
	}
	i := from
	for i < len(s) {
		if next, ok := skipLuaTrivia(s, i); ok {
			i = next
			continue
		}
		if isLuaIdentStart(s[i]) {
			j := i + 1
			for j < len(s) && isLuaIdentByte(s[j]) {
				j++
			}
			if s[i:j] == word {
				return i
			}
			i = j
			continue
		}
		i++
	}
	return -1
}

// skipLuaTrivia 跳过 i 处的字符串或注释，返回跳过后位置。
func skipLuaTrivia(s string, i int) (int, bool) {
	if i >= len(s) {
		return i, false
	}
	if s[i] == '-' && i+1 < len(s) && s[i+1] == '-' {
		// 块注释 --[[ ... ]]（简化：只识别 [[）
		if strings.HasPrefix(s[i+2:], "[[") {
			if end := strings.Index(s[i+4:], "]]"); end >= 0 {
				return i + 4 + end + 2, true
			}
			return len(s), true
		}
		if nl := strings.IndexByte(s[i+2:], '\n'); nl >= 0 {
			return i + 2 + nl + 1, true
		}
		return len(s), true
	}
	if s[i] == '"' || s[i] == '\'' {
		quote := s[i]
		j := i + 1
		for j < len(s) {
			if s[j] == '\\' {
				j += 2
				continue
			}
			if s[j] == quote {
				return j + 1, true
			}
			j++
		}
		return len(s), true
	}
	if s[i] == '[' && i+1 < len(s) && s[i+1] == '[' {
		if end := strings.Index(s[i+2:], "]]"); end >= 0 {
			return i + 2 + end + 2, true
		}
		return len(s), true
	}
	return i, false
}

// findTopLevelWord 查找深度 0 处的关键字（用于 and / or）。
func findTopLevelWord(s, word string) (int, bool) {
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
			if depth > 0 {
				depth--
			}
		}
		if depth > 0 || inStr || !isLuaIdentStart(c) {
			continue
		}
		if i > 0 && isLuaIdentByte(s[i-1]) {
			continue
		}
		if !strings.HasPrefix(s[i:], word) {
			continue
		}
		end := i + len(word)
		if end >= len(s) || !isLuaIdentByte(s[end]) {
			return i, true
		}
	}
	return 0, false
}

func isLuaIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isLuaIdentByte(c byte) bool {
	return isLuaIdentStart(c) || (c >= '0' && c <= '9')
}

func isLuaIdent(s string) bool {
	if s == "" || !isLuaIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isLuaIdentByte(s[i]) {
			return false
		}
	}
	return true
}

// resolveLocalTables 解析 modinfo 里形如
//
//	local text = chinese and { MOD_NAME = "中文名", ... } or { MOD_NAME = "English", ... }
//
// 的本地翻译表，返回 变量名 -> 字段名 -> 字符串值 的映射。
// 多个候选表（and/or 双语）时优先取含中文的那张，与面板语言一致。
func resolveLocalTables(text string) map[string]map[string]string {
	out := map[string]map[string]string{}
	pos := 0
	for {
		idx := findWordOutside(text, "local", pos)
		if idx < 0 {
			return out
		}
		pos = idx + len("local")
		j := pos
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j >= len(text) || !isLuaIdentStart(text[j]) {
			continue
		}
		start := j
		for j < len(text) && isLuaIdentByte(text[j]) {
			j++
		}
		name := text[start:j]
		if name == "function" {
			continue
		}
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j >= len(text) || text[j] != '=' || (j+1 < len(text) && text[j+1] == '=') {
			continue
		}
		rhsStart := j + 1
		rhsEnd := findLuaStatementEnd(text, rhsStart)
		if rhsEnd <= rhsStart {
			continue
		}
		rhs := text[rhsStart:rhsEnd]
		tables := topLevelBraceBlocks(rhs)
		if len(tables) == 0 {
			continue
		}
		var chosen map[string]string
		for _, tb := range tables {
			fields := topLevelFieldsRaw(tb[1 : len(tb)-1])
			m := map[string]string{}
			hasCJK := false
			for k, raw := range fields {
				v := evalHelperExpr(raw, nil, text)
				if s, ok := v.(string); ok {
					m[k] = s
					if containsCJK(s) {
						hasCJK = true
					}
				}
			}
			if chosen == nil {
				chosen = m
			}
			if hasCJK {
				chosen = m
				break
			}
		}
		if chosen != nil {
			out[name] = chosen
		}
	}
}

// findLuaStatementEnd 从表达式起点扫描到顶层换行或分号处。
func findLuaStatementEnd(text string, start int) int {
	depth := 0
	for i := start; i < len(text); i++ {
		if next, ok := skipLuaTrivia(text, i); ok {
			i = next - 1
			continue
		}
		switch text[i] {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			if depth > 0 {
				depth--
			}
		case '\n', ';':
			if depth == 0 {
				return i
			}
		}
	}
	return len(text)
}

// resolveTableField 解析 `localVar.field` 形式的引用；
// 例如 name = text.MOD_NAME、label = text.LANGUAGE_LABEL。
func resolveTableField(expr string, locals map[string]map[string]string) string {
	if len(locals) == 0 {
		return ""
	}
	s := strings.TrimSpace(stripLuaTrailingComment(expr))
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot >= len(s)-1 {
		return ""
	}
	ident := strings.TrimSpace(s[:dot])
	field := strings.TrimSpace(s[dot+1:])
	if !isLuaIdent(ident) || !isLuaIdent(field) {
		return ""
	}
	if tbl, ok := locals[ident]; ok {
		return tbl[field]
	}
	return ""
}
