<script setup lang="ts">
import { computed, provide, ref, watch } from 'vue';
import { RouterLink, RouterView, useRoute } from 'vue-router';
import { useAgentApi } from './github/useAgentApi';
import { githubRepositoryStatus, watchGitHubRepository } from './github/repository';
import { remoteGroups, selectRemote, selectedRemoteKey } from './github/repositories';
import NodeSelector from './NodeSelector.vue';
import { selectedNodeId } from './nodes';
import { sessionRepositoryFilterKey, type SessionRepository } from './session-repositories';

const route = useRoute();
const api = useAgentApi();
watchGitHubRepository(api);

const nodeQuery = computed(() => (selectedNodeId.value === 'local' ? {} : { node: selectedNodeId.value }));

function navigationTarget(name: string) {
  return { name, query: nodeQuery.value };
}

function routeName(): string {
  return typeof route.name === 'string' ? route.name : '';
}

const isIssuesArea = computed(() => routeName().startsWith('github-issue'));
const isPullsArea = computed(() => routeName().startsWith('github-pull'));
const isSessionsArea = computed(() => routeName() === 'sessions');
const sessionRepository = ref<SessionRepository | null>(null);
const sessionRepositories = ref<SessionRepository[]>([]);
provide(sessionRepositoryFilterKey, { selection: sessionRepository, options: sessionRepositories });
function repositoryKey(repository: SessionRepository) {
  return JSON.stringify([repository.nodeId, repository.workspace]);
}
const sessionRepositoryKey = computed({
  get: () => sessionRepository.value ? repositoryKey(sessionRepository.value) : '',
  set: (key) => {
    sessionRepository.value = sessionRepositories.value.find((repository) => repositoryKey(repository) === key) ?? null;
  },
});
watch(isSessionsArea, () => {
  sessionRepository.value = null;
  sessionRepositories.value = [];
});

function onRemoteChange(event: Event) {
  selectRemote((event.target as HTMLSelectElement).value);
}
</script>

<template>
  <div class="shell">
    <nav class="shell-nav" aria-label="共通ナビゲーション">
      <RouterLink :to="navigationTarget('sessions')" class="shell-nav-link" :class="{ active: routeName() === 'sessions' }">Session</RouterLink>
      <RouterLink :to="navigationTarget('github-issues')" class="shell-nav-link" :class="{ active: isIssuesArea }">Issue</RouterLink>
      <RouterLink :to="navigationTarget('github-pulls')" class="shell-nav-link" :class="{ active: isPullsArea }">PR</RouterLink>
      <RouterLink :to="navigationTarget('github-events')" class="shell-nav-link" :class="{ active: routeName() === 'github-events' }">Job</RouterLink>
      <RouterLink :to="navigationTarget('github-settings')" class="shell-nav-link" :class="{ active: routeName() === 'github-settings' }">設定</RouterLink>
      <RouterLink :to="navigationTarget('model-settings')" class="shell-nav-link" :class="{ active: routeName() === 'model-settings' }">モデル</RouterLink>
      <RouterLink :to="navigationTarget('server-settings')" class="shell-nav-link" :class="{ active: routeName() === 'server-settings' }">サーバ</RouterLink>
      <select
        v-if="isSessionsArea"
        v-model="sessionRepositoryKey"
        class="shell-repository"
        aria-label="セッションのリポジトリ"
        :title="sessionRepository?.workspace ?? 'All'"
      >
        <option value="">All</option>
        <option v-for="repository in sessionRepositories" :key="repositoryKey(repository)" :value="repositoryKey(repository)">
          {{ repository.workspace }}<template v-if="repository.nodeId !== 'local'"> · {{ repository.nodeName }}</template>
        </option>
      </select>
      <select
        v-else-if="remoteGroups.length"
        class="shell-repository"
        :class="githubRepositoryStatus"
        aria-label="リモートリポジトリ"
        :title="selectedRemoteKey"
        :value="selectedRemoteKey"
        @change="onRemoteChange"
      >
        <option v-for="group in remoteGroups" :key="group.key" :value="group.key">{{ group.owner }}/{{ group.name }}</option>
      </select>
      <span v-else class="shell-repository idle">リポジトリ未登録</span>
      <NodeSelector />
    </nav>
    <div class="shell-body">
      <RouterView />
    </div>
  </div>
</template>
