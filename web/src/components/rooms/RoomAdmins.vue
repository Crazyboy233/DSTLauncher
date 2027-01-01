<script setup>
// 房间管理员：维护所属房间的 adminlist.txt（每行一个 Klei ID）。
//
// 挂在房间编辑表单里，操作对象是正在编辑的那个房间（roomId）。
// 名单在服务器启动时读取——运行中修改不拦着，但如实提示需重启生效。

import { onMounted, ref, watch } from 'vue';

import Icon from '@/components/ui/Icon.vue';
import UiEmpty from '@/components/ui/UiEmpty.vue';
import { adminApi } from '@/lib/api.js';
import { guard, toast } from '@/lib/toast.js';

const props = defineProps({
  /** 所属房间 id；0 表示房间尚未保存（新建中） */
  roomId: { type: Number, default: 0 },
});

const admins = ref([]);
const file = ref('');
const needRestart = ref(false);
const loadError = ref('');
const input = ref('');
const busy = ref(false);

async function load() {
  const id = props.roomId;
  if (!id) {
    admins.value = [];
    file.value = '';
    needRestart.value = false;
    loadError.value = '';
    return;
  }
  loadError.value = '';
  try {
    const data = await adminApi.list(id);
    // 切换编辑对象后丢弃过期响应，避免把旧房间的名单写进新房间
    if (props.roomId !== id) return;
    admins.value = data.admins || [];
    file.value = data.file || '';
    needRestart.value = !!data.needRestart;
  } catch (err) {
    if (props.roomId !== id) return;
    loadError.value = err.message;
  }
}

onMounted(load);
// 新建房间保存后 id 从 0 变成真实 id，需要重新拉取；直接编辑已有房间时挂载即加载
watch(() => props.roomId, load);

async function add() {
  const id = props.roomId;
  const kleiId = input.value.trim();
  if (!id || !kleiId) return;
  // 只卡 KU_ 前缀与空格：ID 写错时服务器匹配不上、该行不生效，
  // 前端不做字符集/长度校验（官方允许 KU_ + [A-Za-z0-9_]）。
  if (!/^KU_[!-~]+$/i.test(kleiId)) {
    toast('Klei ID 不合法：应以 KU_ 开头、不含空格', 'err');
    return;
  }

  busy.value = true;
  const { ok, data } = await guard(() => adminApi.add(id, kleiId));
  busy.value = false;
  if (!ok) return;
  admins.value = data.admins;
  needRestart.value = !!data.needRestart;
  input.value = '';
  toast(`已添加管理员 ${kleiId.toUpperCase().slice(0, 8)}…（重启后生效）`);
}

async function remove(target) {
  const id = props.roomId;
  if (!id) return;
  if (!confirm(`移除管理员 ${target}？`)) return;

  const { ok, data } = await guard(() => adminApi.remove(id, target));
  if (!ok) return;
  admins.value = data.admins;
  needRestart.value = !!data.needRestart;
  toast('已移除（重启后生效）');
}
</script>

<template>
  <section class="form-section">
    <h3>房间管理员</h3>
    <p class="field-tip" style="margin-bottom: 12px">
      写入本房间的 adminlist.txt；名单在服务器启动时读取，修改后需重启房间生效。
    </p>

    <UiEmpty v-if="!roomId" icon="users" text="先保存房间，再添加管理员" />
    <p v-else-if="loadError" class="field-tip">读取失败：{{ loadError }}</p>

    <template v-else>
      <p v-if="file" class="path-line" style="margin-bottom: 12px">{{ file }}</p>

      <div class="inline-row" style="max-width: 560px">
        <input
          v-model="input"
          class="input mono"
          placeholder="输入 Klei ID（KU_ 开头）"
          autocomplete="off"
          spellcheck="false"
          @keydown.enter="add"
        >
        <button class="btn btn-primary" :disabled="busy || !input.trim()" @click="add">
          <Icon name="plus" size="14" />添加
        </button>
      </div>
      <p class="field-tip" style="margin-top: 6px">
        游戏内按 ` 反引号打开控制台，输入 TheNet:GetUserID() 可查看自己的 Klei ID。
      </p>

      <div v-if="needRestart" class="notice" style="margin-top: 12px">
        <Icon name="info" size="16" />
        <span>房间正在运行：名单的增删将在<strong>下次重启房间</strong>后生效。</span>
      </div>

      <div v-if="admins.length" class="admin-list">
        <div v-for="id in admins" :key="id" class="admin-row">
          <Icon class="admin-row-icon" name="users" size="14" />
          <span class="mono">{{ id }}</span>
          <button class="btn btn-sm btn-danger" @click="remove(id)">移除</button>
        </div>
      </div>
      <UiEmpty v-else icon="users" text="暂无管理员。房主（服务器持有者）默认就是管理员" />
    </template>
  </section>
</template>
