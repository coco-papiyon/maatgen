<script setup lang="ts">
import type { Provider } from '@maatgen/protocol';
import { ref, watch } from 'vue';
import { useAgentApi } from '../github/useAgentApi';
import { selectedNodeId } from '../nodes';

const api = useAgentApi();

interface ModelRow {
  id: Provider['id'];
  label: string;
  text: string;
  savedText: string;
  saving: boolean;
  saved: boolean;
  error: string;
}

const rows = ref<ModelRow[]>([]);
const loading = ref(false);
const error = ref('');

function toRow(provider: Provider): ModelRow {
  const text = provider.models.join('\n');
  return { id: provider.id, label: provider.label, text, savedText: text, saving: false, saved: false, error: '' };
}

async function save(row: ModelRow) {
  const nodeId = selectedNodeId.value;
  const models = row.text.split('\n').map((line) => line.trim()).filter(Boolean);
  row.saving = true;
  row.error = '';
  try {
    const provider = await api.setProviderModels(row.id, models, nodeId);
    Object.assign(row, toRow(provider), { saved: true });
  } catch (cause) {
    row.error = cause instanceof Error ? cause.message : String(cause);
  } finally {
    row.saving = false;
  }
}

watch(selectedNodeId, async (nodeId, _, onCleanup) => {
  let current = true;
  onCleanup(() => { current = false; });
  rows.value = [];
  loading.value = true;
  error.value = '';
  try {
    const { providers } = await api.listProviders(nodeId, true);
    if (current) rows.value = providers.map(toRow);
  } catch (cause) {
    if (current) error.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    if (current) loading.value = false;
  }
}, { immediate: true });
</script>

<template>
  <div class="github-view">
    <h1 class="github-view-title">対応モデル</h1>
    <p v-if="loading" role="status">モデル設定を読み込み中…</p>
    <p v-else-if="error" class="github-error" role="alert">{{ error }}</p>
    <p v-else-if="!rows.length">設定済みのプロバイダーがありません。</p>
    <form v-for="row in rows" :key="row.id" class="github-card model-settings-card" @submit.prevent="save(row)">
      <h2>{{ row.label }}</h2>
      <label :for="`provider-models-${row.id}`">モデル ID（1 行に 1 件）</label>
      <textarea
        :id="`provider-models-${row.id}`"
        v-model="row.text"
        :aria-label="`${row.label} のモデル ID`"
        :disabled="row.saving"
        rows="6"
        spellcheck="false"
        @input="row.saved = false"
      />
      <div class="github-form-actions">
        <button :disabled="row.saving || row.text === row.savedText" type="submit">
          {{ row.saving ? '保存中…' : '保存' }}
        </button>
        <span v-if="row.saved" role="status">保存しました</span>
      </div>
      <p v-if="row.error" class="github-error" role="alert">{{ row.error }}</p>
    </form>
  </div>
</template>

<style scoped>
.model-settings-card { max-width: 620px; }
.model-settings-card label { color: var(--muted); font-size: 12px; }
.model-settings-card button:disabled { opacity: .5; cursor: default; }
.model-settings-card textarea {
  display: block;
  width: 100%;
  resize: vertical;
  margin: 6px 0 12px;
  padding: 8px 10px;
  border: 1px solid var(--line);
  border-radius: 5px;
  color: inherit;
  background: var(--panel-soft);
  font: 12px/1.5 ui-monospace, monospace;
}
</style>
