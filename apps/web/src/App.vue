<script setup lang="ts">
import type { AgentRun, AgentSession, ApprovalDecision, ApprovalDecisionRequest, ChangeSet, CommandApproval, NodeScopedSession, Provider, ProviderUsage, SessionEvent, TokenUsage, UsageSummary } from '@maatgen/protocol';
import { computed, inject, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { AgentApiError, httpAgentApi, type AgentApi, type GitStatus, type GitStatusFile, type ReasoningEffort, type SessionStatusFilter, type SessionUsage, type SourceStats, type UsageGranularity, type WorkspaceFileContent, type WorkspaceFileNode } from './api';
import { reasoningEffortOptions } from './constants';
import { SessionEventStream, type EventStreamFactory, type EventStreamLike, type EventStreamState } from './event-stream';
import FileTree from './FileTree.vue';
import { githubWorkspace } from './github/workspace';
import { renderMarkdown } from './markdown';
import { colorForNode } from './nodeColors';
import { initializeNodes, nodes, selectNode, selectedNode, selectedNodeId } from './nodes';
import { sessionRepositoryFilterKey } from './session-repositories';
import UsageBarChart, { type UsageSeriesDef, type UsageStackedPeriod } from './UsageBarChart.vue';

const USAGE_PROVIDER_ORDER = ['codex', 'claude', 'copilot'] as const;
const USAGE_PROVIDER_COLORS: Record<(typeof USAGE_PROVIDER_ORDER)[number], string> = {
  codex: '#3987e5',
  claude: '#d95926',
  copilot: '#199e70',
};
const USAGE_MODEL_COLORS = ['#3987e5', '#d95926', '#199e70', '#c98500', '#d55181', '#3f8f3f', '#9085e9', '#e66767'];
const USAGE_OTHER_SERIES_KEY = '__other__';
const USAGE_OTHER_SERIES_COLOR = '#6b7570';
const USAGE_TOKEN_TYPE_SERIES: UsageSeriesDef[] = [
  { key: 'input', label: 'Input', color: '#3987e5' },
  { key: 'cache', label: 'Cache', color: '#199e70' },
  { key: 'output', label: 'Output', color: '#d95926' },
  { key: 'reasoning', label: 'Reasoning', color: '#9085e9' },
];

const props = defineProps<{
  agentApi?: AgentApi;
  eventStreamFactory?: EventStreamFactory;
}>();
// The app shell (see Shell.vue/router.ts) mounts this component through
// vue-router, where props can't be passed directly; it provides these same
// two values instead. Direct props still win, so existing tests that mount
// App.vue standalone with props are unaffected.
const api = props.agentApi ?? inject<AgentApi>('agentApi', httpAgentApi);
const createEventStream =
  props.eventStreamFactory ?? inject<EventStreamFactory>('eventStreamFactory', (options) => new SessionEventStream(options));

const sessions = ref<AgentSession[]>([]);
const unreadSessionIDs = ref<Set<string>>(new Set());
const sessionReadSequenceKey = 'maatgen.sessionReadSequences';
const sessionReadSequences = loadSessionReadSequences();
const providers = ref<Provider[]>([]);
const creationProviders = ref<Provider[]>([]);
// Node relay (ADR-009 Decision 5): every per-node preference below is keyed
// by node id, but the "local" node keeps the exact same key it always had
// (no ".local" suffix) so existing localStorage data and tests survive
// unchanged; only a connected lower node gets a suffixed key, since its
// Workspace paths and installed Providers can differ entirely from the
// upper node's own.
function providerStorageKeyFor(nodeId: string): string {
  return nodeId === 'local' ? 'maatgen.provider' : `maatgen.provider.${nodeId}`;
}
const storedProvider = localStorage.getItem(providerStorageKeyFor(selectedNodeId.value)) as AgentSession['agent'] | null;
const newSessionProvider = ref<AgentSession['agent']>(storedProvider || 'codex');
const sessionHostKey = 'maatgen.sessionHost';
const storedSessionHost = localStorage.getItem(sessionHostKey);
const sessionHostId = ref(storedSessionHost || selectedNodeId.value);
const selectedModel = ref('');
const reasoningEffort = ref<ReasoningEffort | ''>('');
const autoApprove = ref(false);
const nextSessionCursor = ref('');
const loadingMoreSessions = ref(false);
const sessionPageSize = 25;
let localSessionListRequest = 0;
let repositorySessionListRequest = 0;
let aggregateSessionListRequest = 0;
const sessionStatusFilterKey = 'maatgen.sessionStatusFilter';
const storedSessionStatusFilter = localStorage.getItem(sessionStatusFilterKey) as SessionStatusFilter | null;
const sessionStatusFilter = ref<SessionStatusFilter>(
  storedSessionStatusFilter === 'closed' || storedSessionStatusFilter === 'all' ? storedSessionStatusFilter : 'active',
);
// Cross-server aggregate view (ADR-009 Decision 5.1): showAllServers swaps
// the sidebar's session source from this node's own sessions.value to
// allServerSessions.value (GET /api/sessions/all), without touching the
// single-node Chat/Diff/Usage machinery below, which still always operates
// on whichever one node selectedNodeId names.
const showAllServersKey = 'maatgen.showAllServers';
const showAllServers = ref(localStorage.getItem(showAllServersKey) !== '0');
const allServerSessions = ref<NodeScopedSession[]>([]);
const repositoryFilter = inject(sessionRepositoryFilterKey, null);
const repositoryQuery = computed(() => {
  const repository = repositoryFilter?.selection.value;
  return repository && (showAllServers.value || repository.nodeId === selectedNodeId.value)
    ? { repository, status: sessionStatusFilter.value }
    : null;
});
const repositorySessions = ref<AgentSession[]>([]);
const repositoryNextCursor = ref('');
const sidebarNextCursor = computed(() => repositoryQuery.value ? repositoryNextCursor.value : showAllServers.value ? '' : nextSessionCursor.value);
let repositoryOptionsRequest = 0;
// Set by openSessionListItem just before switching to a different node so
// that loadNodeContext's watcher-driven reload opens this specific Session
// instead of falling back to "first active" — the watcher fires
// asynchronously, so this is the only way to pass along "and select this
// one" across that gap.
let pendingSessionId: string | undefined;
interface SessionListItem {
  session: AgentSession;
  nodeId: string;
  nodeName?: string;
}
const displayedSessions = computed<SessionListItem[]>(() => {
  if (repositoryQuery.value) {
    const { nodeId, nodeName } = repositoryQuery.value.repository;
    return repositorySessions.value.map((session) => ({ session, nodeId, nodeName: showAllServers.value ? nodeName : undefined }));
  }
  if (showAllServers.value) {
    return allServerSessions.value.map((session) => ({ session, nodeId: session.nodeId, nodeName: session.nodeName }));
  }
  return sessions.value.map((session) => ({ session, nodeId: selectedNodeId.value }));
});
const selected = ref<AgentSession>();
const events = ref<SessionEvent[]>([]);
// Raw/copy toolbar (only shown on a Run's final assistant reply, never on an
// intermediate provider message): rawViewEventIds tracks which messages are
// currently showing their raw markdown source instead of the rendered HTML,
// and copiedEventId briefly labels whichever Copy button was just clicked.
const rawViewEventIds = ref<Set<string>>(new Set());
const copiedEventId = ref('');
let copiedEventTimer: number | undefined;
const changes = ref<ChangeSet>(emptyChangeSet(''));
const usage = ref<SessionUsage>(emptySessionUsage(''));
const providerUsage = ref<ProviderUsage>();
const providerUsageDetailOpen = ref(false);
const providerUsageDetailLoading = ref(false);
const providerUsageDetailError = ref('');
const allProviderUsage = ref<ProviderUsage[]>([]);
const sourceStats = ref<SourceStats>(emptySourceStats(''));
const approvals = ref<CommandApproval[]>([]);
const approvalRule = ref('');
const workspace = ref('');
function workspaceHistoryKeyFor(nodeId: string): string {
  return nodeId === 'local' ? 'maatgen.workspaceHistory' : `maatgen.workspaceHistory.${nodeId}`;
}
const workspaceHistoryLimit = 20;
const workspaceHistory = ref<string[]>(loadWorkspaceHistory(sessionHostId.value));
const workspaceHistoryOpen = ref(false);
const prompt = ref('');
const activeRun = ref<AgentRun>();
let nodeContextReady = false;
const busy = ref(false);
const error = ref('');
const streamError = ref('');
const streamState = ref<EventStreamState>('disconnected');
const diagnostic = ref<{ kind: 'manager' | 'codex' | 'claude' | 'copilot'; title: string; message: string }>();
const selectedChangeId = ref('');
const selectedRunId = ref('');
type SidePanel = 'usage' | 'changes' | 'sourceStats' | 'files' | 'git';
const storedSidePanel = localStorage.getItem('maatgen.sidePanel');
const activeSidePanel = ref<SidePanel>(
  storedSidePanel === 'usage' || storedSidePanel === 'sourceStats' || storedSidePanel === 'files' || storedSidePanel === 'git' ? storedSidePanel : 'changes',
);
const gitStatus = ref<GitStatus>(emptyGitStatus(''));
const gitLoading = ref(false);
const gitError = ref('');
const commitMessage = ref('');
const fileTree = ref<WorkspaceFileNode[]>([]);
const fileTreeSessionId = ref('');
const fileTreeLoading = ref(false);
const fileTreeError = ref('');
const viewingFilePath = ref('');
const viewingFileContent = ref<WorkspaceFileContent>();
const viewingFileLoading = ref(false);
const viewingFileError = ref('');
const viewingFileRaw = ref(false);
const viewingFileCopied = ref(false);
let viewingFileCopiedTimer: number | undefined;
const showSystemMessages = ref(localStorage.getItem('maatgen.showSystemMessages') === 'true');
const usageSummaryOpen = ref(false);
const usageSummaryGranularity = ref<UsageGranularity>('day');
const usageSummaryProvider = ref('');
const usageSummaryProviders = ref<string[]>([]);
const usageSummaryModel = ref('');
const usageSummaryModels = ref<string[]>([]);
const usageSummaryData = ref<UsageSummary>({ granularity: 'day', seriesBy: 'provider', periods: [] });
const usageSummaryLoading = ref(false);
const usageSummaryError = ref('');
const showAiCredits = ref(false);
const showTokens = ref(false);
const mentionFiles = ref<string[]>([]);
const mentionActiveIndex = ref(0);
const mentionQuery = ref('');
const mentionVisible = ref(false);
const mentionDebounceTimer = ref<number>();
let sessionPollTimer: number | undefined;
let eventStream: EventStreamLike | undefined;
const timelineElement = ref<HTMLElement>();
const textareaElement = ref<HTMLTextAreaElement>();

const lastSequence = computed(() => events.value.at(-1)?.sequence ?? 0);
const visibleEvents = computed(() => events.value
  .filter((event) => showSystemMessages.value || !['command_started', 'command_completed', 'file_change_reported'].includes(event.type))
  .filter((event) => hasVisibleEventText(event)));
// The last assistant_message per Run is that Run's final reply to the
// instruction; intermediate assistant_message/reasoning_summary events within
// the same Run never get the raw/copy toolbar. Iterating in order and letting
// each later assistant_message overwrite the map entry for its group leaves
// only the last one per group by the time the loop finishes. An event with no
// runId (should not happen for a real Run-generated message, but keeps this
// safe if it ever does) falls back to grouping by its own id, so it is
// trivially "final" rather than silently losing the toolbar.
const finalAssistantMessageEventIds = computed(() => {
  const lastByRun = new Map<string, string>();
  for (const event of visibleEvents.value) {
    if (event.type !== 'assistant_message') continue;
    lastByRun.set(event.runId ?? event.id, event.id);
  }
  return new Set(lastByRun.values());
});
const isActive = computed(() => selected.value?.status === 'active');
const isClosed = computed(() => selected.value?.status === 'closed');
const isDirectoryWorkspace = computed(() => selected.value?.workspaceKind === 'directory');
const selectedChange = computed(() => changes.value.files.find((file) => file.id === selectedChangeId.value));
const selectedRunEntry = computed(() => usage.value.runs.find((entry) => entry.run.id === selectedRunId.value));
const viewingFileIsMarkdown = computed(() => /\.mdx?$/i.test(viewingFilePath.value));
const viewingFileHtml = computed(() => (viewingFileContent.value ? renderMarkdown(viewingFileContent.value.content) : ''));
const usageSeries = computed<UsageSeriesDef[]>(() => {
  if (usageSummaryData.value.seriesBy === 'model') {
    const models = usageSummaryModels.value.slice(0, USAGE_MODEL_COLORS.length);
    const series = models.map((model, index) => ({ key: model, label: model, color: USAGE_MODEL_COLORS[index]! }));
    if (usageSummaryModels.value.length > USAGE_MODEL_COLORS.length) {
      series.push({ key: USAGE_OTHER_SERIES_KEY, label: 'Other', color: USAGE_OTHER_SERIES_COLOR });
    }
    return series;
  }
  return USAGE_PROVIDER_ORDER.map((provider) => ({ key: provider, label: provider, color: USAGE_PROVIDER_COLORS[provider] }));
});

function usageStackedPeriods(metric: 'costUsd' | 'aiCredits' | 'totalTokens'): UsageStackedPeriod[] {
  const knownKeys = new Set(usageSeries.value.map((item) => item.key));
  return usageSummaryData.value.periods.map((period) => {
    const values: Record<string, number> = {};
    for (const point of period.series) {
      const key = knownKeys.has(point.key) ? point.key : USAGE_OTHER_SERIES_KEY;
      values[key] = (values[key] ?? 0) + point[metric];
    }
    return { period: period.period, values };
  });
}

const usageSummaryCostPeriods = computed(() => usageStackedPeriods('costUsd'));
const usageSummaryCreditsPeriods = computed(() => usageStackedPeriods('aiCredits'));
const usageSummaryTokenPeriods = computed(() => usageStackedPeriods('totalTokens'));
const usageSummaryHasCredits = computed(() => usageSummaryData.value.periods.some((period) => period.aiCredits > 0));
const usageSummaryHasTokens = computed(() => usageSummaryData.value.periods.some((period) => period.totalTokens > 0));
const tokenChartMode = ref<'series' | 'type'>('series');
const usageSummaryTokenTypePeriods = computed<UsageStackedPeriod[]>(() =>
  usageSummaryData.value.periods.map((period) => ({
    period: period.period,
    values: {
      input: Math.max(0, period.inputTokens - period.cachedInputTokens),
      cache: period.cachedInputTokens,
      output: Math.max(0, period.outputTokens - period.reasoningOutputTokens),
      reasoning: period.reasoningOutputTokens,
    },
  })),
);
const activeTokenSeries = computed(() => (tokenChartMode.value === 'type' ? USAGE_TOKEN_TYPE_SERIES : usageSeries.value));
const activeTokenPeriods = computed(() => (tokenChartMode.value === 'type' ? usageSummaryTokenTypePeriods.value : usageSummaryTokenPeriods.value));
const selectedRunEvents = computed(() => events.value.filter((event) => event.runId === selectedRunId.value));
const selectedRunCommands = computed(() => {
  type Command = { id: string; command: string; status?: string; output?: string; error?: string; exitCode?: number };
  const commands = new Map<string, Command>();
  for (const event of selectedRunEvents.value) {
    if (event.type !== 'command_started' && event.type !== 'command_completed') continue;
    const data = event.data as Record<string, unknown> | undefined;
    const id = typeof data?.itemId === 'string' ? data.itemId : event.id;
    const current = commands.get(id) ?? { id, command: '' };
    if (typeof data?.command === 'string') current.command = data.command;
    if (typeof data?.status === 'string') current.status = data.status;
    if (typeof data?.aggregatedOutput === 'string') current.output = data.aggregatedOutput;
    if (data?.result !== undefined) current.output = typeof data.result === 'string' ? data.result : JSON.stringify(data.result, null, 2);
    if (data?.error !== undefined) current.error = typeof data.error === 'string' ? data.error : JSON.stringify(data.error, null, 2);
    if (typeof data?.exitCode === 'number') current.exitCode = data.exitCode;
    commands.set(id, current);
  }
  return [...commands.values()];
});
const activeProvider = computed(() => selected.value?.agent ?? newSessionProvider.value);
const selectedSessionHost = computed(() => nodes.value.find((node) => node.id === sessionHostId.value));
const pendingApproval = computed(() => approvals.value.find((approval) => approval.status === 'pending'));
const availableModels = computed(() => providers.value.find((provider) => provider.id === activeProvider.value)?.models ?? []);
const providerLabel = computed(() => providers.value.find((provider) => provider.id === activeProvider.value)?.label ?? activeProvider.value);
const selectedModelPricing = computed(() => {
  if (!selectedModel.value) return null;
  return providers.value.find((p) => p.id === activeProvider.value)?.pricing?.[selectedModel.value] ?? null;
});
const restorableChanges = computed(() => changes.value.files.reduce((total, file) => {
  if (file.restoreMode === 'file') return total + (file.status !== 'restored' ? 1 : 0);
  return total + file.hunks.filter((hunk) => hunk.status !== 'restored').length;
}, 0));
const statusLabel = computed(() => {
  if (!selected.value) return '待機中';
  if (pendingApproval.value) return 'コマンド承認待ち';
  if (activeRun.value?.status === 'queued') return 'リポジトリの空きを待機中';
  if (activeRun.value) return `${providerLabel.value} 実行中`;
  return selected.value.status === 'active' ? '準備完了' : '終了済み';
});
const streamLabel = computed(() => ({
  connecting: '接続中',
  connected: 'Live',
  reconnecting: '再接続中',
  disconnected: 'Offline',
})[streamState.value]);

function scrollTimelineToBottom() {
  void nextTick(() => {
    const element = timelineElement.value;
    if (element) element.scrollTop = element.scrollHeight;
  });
}

function restoreActiveRun(items: SessionEvent[]) {
  const terminalRunIDs = new Set(items
    .filter((event) => ['run_completed', 'run_failed', 'run_cancelled'].includes(event.type))
    .map((event) => event.runId)
    .filter((id): id is string => Boolean(id)));
  const startedWithoutTerminal = [...items].reverse().find((event) => event.type === 'run_started'
    && Boolean(event.runId)
    && !terminalRunIDs.has(event.runId!));
  const prompt = [...items].reverse().find((event) => event.type === 'user_prompt'
    && Boolean(event.runId)
    && !terminalRunIDs.has(event.runId!)) ?? startedWithoutTerminal;
  if (!prompt?.runId) {
    if (activeRun.value && terminalRunIDs.has(activeRun.value.id)) activeRun.value = undefined;
    return;
  }
  const started = items.find((event) => event.type === 'run_started' && event.runId === prompt.runId);
  const userPrompt = items.find((event) => event.type === 'user_prompt' && event.runId === prompt.runId);
  activeRun.value = {
    id: prompt.runId,
    sessionId: prompt.sessionId,
    status: started ? 'running' : 'queued',
    prompt: userPrompt ? eventText(userPrompt) : '',
    ...(started ? { startedAt: started.timestamp } : {}),
  };
}

function toggleSystemMessages() {
  localStorage.setItem('maatgen.showSystemMessages', String(showSystemMessages.value));
}

async function selectSidePanel(panel: SidePanel) {
  activeSidePanel.value = panel;
  localStorage.setItem('maatgen.sidePanel', panel);
  if (panel === 'files') await loadFileTree();
  if (panel === 'git') await loadGitStatus();
}

async function loadGitStatus() {
  if (!selected.value || isDirectoryWorkspace.value) return;
  gitLoading.value = true;
  gitError.value = '';
  try {
    gitStatus.value = await api.getGitStatus(selected.value.id);
  } catch (cause) {
    gitError.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    gitLoading.value = false;
  }
}

async function loadFileTree() {
  if (!selected.value) return;
  if (fileTreeSessionId.value === selected.value.id) return;
  const sessionId = selected.value.id;
  fileTreeLoading.value = true;
  fileTreeError.value = '';
  try {
    fileTree.value = await api.getWorkspaceFileTree(sessionId, '');
    fileTreeSessionId.value = sessionId;
  } catch (cause) {
    fileTreeError.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    fileTreeLoading.value = false;
  }
}

function loadWorkspaceDirectory(path: string): Promise<WorkspaceFileNode[]> {
  if (!selected.value) return Promise.resolve([]);
  return api.getWorkspaceFileTree(selected.value.id, path);
}

async function openWorkspaceFile(path: string) {
  if (!selected.value) return;
  selectedRunId.value = '';
  viewingFilePath.value = path;
  viewingFileContent.value = undefined;
  viewingFileError.value = '';
  viewingFileRaw.value = false;
  viewingFileCopied.value = false;
  window.clearTimeout(viewingFileCopiedTimer);
  viewingFileLoading.value = true;
  try {
    viewingFileContent.value = await api.readWorkspaceFile(selected.value.id, path);
  } catch (cause) {
    viewingFileError.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    viewingFileLoading.value = false;
  }
}

function closeFileView() {
  viewingFilePath.value = '';
  viewingFileContent.value = undefined;
  viewingFileError.value = '';
  viewingFileRaw.value = false;
  viewingFileCopied.value = false;
  window.clearTimeout(viewingFileCopiedTimer);
}

async function copyViewingFile() {
  if (!viewingFileContent.value || viewingFileContent.value.binary) return;
  try {
    await navigator.clipboard.writeText(viewingFileContent.value.content);
    viewingFileCopied.value = true;
    window.clearTimeout(viewingFileCopiedTimer);
    viewingFileCopiedTimer = window.setTimeout(() => {
      viewingFileCopied.value = false;
    }, 1500);
  } catch (cause) {
    handleFailure(cause);
  }
}

function selectRun(runId: string) {
  selectedRunId.value = runId;
}

function closeRunDetail() {
  selectedRunId.value = '';
}

function persistNewSessionProvider() {
  localStorage.setItem(providerStorageKeyFor(sessionHostId.value), newSessionProvider.value);
}

async function selectSessionHost(event: Event) {
  const nodeId = (event.target as HTMLSelectElement).value;
  if (!nodeId || nodeId === sessionHostId.value) return;
  workspaceHistoryOpen.value = false;
  sessionHostId.value = nodeId;
  localStorage.setItem(sessionHostKey, nodeId);
  await act(() => loadSessionCreationContext(nodeId));
}

function eventText(event: SessionEvent): string {
  const data = event.data as Record<string, unknown> | undefined;
  if (typeof data?.text === 'string') return data.text;
  if (typeof data?.message === 'string') return data.message;
  if (typeof data?.command === 'string') return data.command;
  if (event.type === 'run_started') return `${providerLabel.value}が作業を開始しました`;
  if (event.type === 'run_completed') return 'Runが完了しました';
  if (event.type === 'run_failed') return 'Runがエラーで終了しました';
  if (event.type === 'run_cancelled') return 'Runをキャンセルしました';
  if (event.type === 'usage_reported') {
    if (typeof data?.aiCredits === 'number') return `AI credits: ${formatCredits(data.aiCredits)}`;
    const total = data?.totalTokens ?? data?.total_tokens;
    return total ? `Token usage: ${String(total)}` : 'Token usageを更新しました';
  }
  return event.type.replaceAll('_', ' ');
}

function isTokenUsageOnly(text: string): boolean {
  const lines = text.split(/\r?\n/).map((line) => line.trim()).filter(Boolean);
  if (!lines.length || !lines.some((line) => /token\s+usage/i.test(line))) return false;
  if (lines.length === 1 && /^token\s+usage\s*:\s*\S.*$/i.test(lines[0]!)) return true;
  return lines.every((line) => /^\|.*\|$/.test(line) || /^\|?[\s:|-]+\|?$/.test(line));
}

function hasVisibleEventText(event: SessionEvent): boolean {
  const text = eventText(event);
  return text.trim() !== '' && !isTokenUsageOnly(text);
}

function eventKind(event: SessionEvent): string {
  if (event.type === 'user_prompt') return 'user';
  if (event.type === 'assistant_message') return 'assistant';
  if (event.type.includes('failed') || event.type === 'error') return 'error';
  return 'system';
}

function eventLabel(event: SessionEvent): string {
  if (event.type === 'command_approval_requested') return 'APPROVAL REQUIRED';
  if (event.type === 'command_approval_decided') {
    const status = (event.data as Record<string, unknown> | undefined)?.status;
    if (status === 'approved') return 'APPROVED';
    if (status === 'denied') return 'DENIED';
    if (status === 'cancelled') return 'CANCELLED';
    if (status === 'expired') return 'EXPIRED';
    return 'APPROVAL DECIDED';
  }
  return eventKind(event) === 'assistant' ? providerLabel.value.toUpperCase() : eventKind(event).toUpperCase();
}

function eventHtml(event: SessionEvent): string {
  const data = event.data as Record<string, unknown> | undefined;
  if (event.type === 'assistant_message' || event.type === 'reasoning_summary') {
    return renderMarkdown(typeof data?.text === 'string' ? data.text : '');
  }
  return '';
}

function isFinalAssistantMessage(event: SessionEvent): boolean {
  return finalAssistantMessageEventIds.value.has(event.id);
}

function toggleRawView(eventId: string) {
  const next = new Set(rawViewEventIds.value);
  if (next.has(eventId)) next.delete(eventId);
  else next.add(eventId);
  rawViewEventIds.value = next;
}

async function copyEventText(event: SessionEvent) {
  try {
    await navigator.clipboard.writeText(eventText(event));
    copiedEventId.value = event.id;
    window.clearTimeout(copiedEventTimer);
    copiedEventTimer = window.setTimeout(() => {
      if (copiedEventId.value === event.id) copiedEventId.value = '';
    }, 1500);
  } catch (cause) {
    handleFailure(cause);
  }
}

function shortPath(path: string): string {
  const parts = path.replaceAll('\\', '/').split('/');
  return parts.slice(-2).join('/');
}

function sessionTitle(session: AgentSession): string {
  return session.firstPrompt?.trim().split(/\r?\n/, 1)[0]?.trimEnd() || shortPath(session.workspace);
}

function directoryName(path: string): string {
  const parts = path.replaceAll('\\', '/').split('/').filter(Boolean);
  return parts[parts.length - 1] ?? path;
}

function loadSessionReadSequences(): Record<string, number> {
  try {
    const parsed = JSON.parse(localStorage.getItem(sessionReadSequenceKey) ?? '{}') as unknown;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    return Object.fromEntries(Object.entries(parsed).filter(([, value]) => typeof value === 'number' && Number.isSafeInteger(value)));
  } catch {
    return {};
  }
}

function loadWorkspaceHistory(nodeId: string): string[] {
  try {
    const parsed = JSON.parse(localStorage.getItem(workspaceHistoryKeyFor(nodeId)) ?? '[]') as unknown;
    return Array.isArray(parsed) ? parsed.filter((item): item is string => typeof item === 'string') : [];
  } catch {
    return [];
  }
}

function rememberWorkspace(path: string) {
  workspaceHistory.value = [path, ...workspaceHistory.value.filter((item) => item !== path)].slice(0, workspaceHistoryLimit);
  localStorage.setItem(workspaceHistoryKeyFor(sessionHostId.value), JSON.stringify(workspaceHistory.value));
}

function toggleWorkspaceHistory() {
  if (busy.value || workspaceHistory.value.length === 0) return;
  workspaceHistoryOpen.value = !workspaceHistoryOpen.value;
}

function selectWorkspaceHistory(path: string) {
  workspace.value = path;
  workspaceHistoryOpen.value = false;
}

async function loadSessionCreationContext(nodeId: string) {
  const [catalog, defaultWorkspace] = await Promise.all([
    api.listProviders(nodeId),
    api.getDefaultWorkspace(nodeId),
  ]);
  if (sessionHostId.value !== nodeId) return;
  creationProviders.value = catalog.providers;
  workspace.value = defaultWorkspace;
  workspaceHistory.value = loadWorkspaceHistory(nodeId);
  const storedProviderForHost = localStorage.getItem(providerStorageKeyFor(nodeId)) as AgentSession['agent'] | null;
  newSessionProvider.value = storedProviderForHost || newSessionProvider.value;
  if (!creationProviders.value.some((provider) => provider.id === newSessionProvider.value) && creationProviders.value[0]) {
    newSessionProvider.value = creationProviders.value[0].id;
  }
  persistNewSessionProvider();
}

// Shared by onMounted (first load) and loadNodeContext (switching nodes):
// fetches the Provider catalog and Session list for the node selected by
// the top-right server filter. Session creation has its own host context.
async function loadWorkspaceContextForCurrentNode() {
  const [catalog] = await Promise.all([
    api.listProviders(),
    refreshSessions(true),
  ]);
  providers.value = catalog.providers;
}

async function loadNodeContext(nodeId: string) {
  const targetId = pendingSessionId;
  pendingSessionId = undefined;
  eventStream?.stop();
  eventStream = undefined;

  // Everything below is Session/Workspace state scoped to the previous
  // node; selectSession() (called from loadWorkspaceContextForCurrentNode's
  // caller below, if a Session is found) repopulates it for the new one.
  selected.value = undefined;
  sessions.value = [];
  nextSessionCursor.value = '';

  const node = nodes.value.find((item) => item.id === nodeId);
  if (node && node.status !== 'connected') {
    // Offline node: nothing to fetch. The template shows an empty state
    // from selectedNode.status instead of an error.
    return;
  }

  await act(async () => {
    await loadWorkspaceContextForCurrentNode();
    if (selectedNodeId.value !== nodeId) return;
    const target = targetId
      ? sessions.value.find((session) => session.id === targetId) ?? await api.getSession(targetId)
      : sessions.value.find((session) => session.status === 'active') ?? sessions.value[0];
    if (target && selectedNodeId.value === nodeId) await selectSession(target);
  });
}

function isUnreadEvent(event: SessionEvent): boolean {
  return ['assistant_message', 'reasoning_summary', 'run_completed', 'run_failed', 'run_cancelled', 'command_approval_requested'].includes(event.type);
}

function changePath(file: ChangeSet['files'][number]): string {
  return file.newPath ?? file.oldPath ?? 'unknown';
}

function restoreTargetStatus(target: { status: string }): string {
  return target.status.replaceAll('_', ' ');
}

function emptyChangeSet(sessionId: string): ChangeSet {
  return { sessionId, runId: '', checkpointId: '', beforeTree: '', afterTree: '', files: [] };
}

function emptySessionUsage(sessionId: string): SessionUsage {
  return { sessionId, summary: { source: 'unknown' }, runs: [] };
}

function emptySourceStats(sessionId: string): SourceStats {
  return { sessionId, languages: [], total: { language: '', files: 0, blank: 0, comment: 0, code: 0 } };
}

function emptyGitStatus(sessionId: string): GitStatus {
  return { sessionId, ahead: 0, behind: 0, files: [] };
}

function gitFileStatus(file: GitStatusFile): string {
  if (file.indexStatus === '?' || file.worktreeStatus === '?') return 'U';
  return file.worktreeStatus || file.indexStatus || 'M';
}

function formatTokens(value?: number): string {
  return value === undefined ? '—' : value.toLocaleString('en-US');
}

function formatRelativeTime(isoString: string, now: Date = new Date()): string {
  const then = new Date(isoString);
  const diff = now.getTime() - then.getTime();
  const minutes = Math.floor(diff / 60000);
  const hours = Math.floor(minutes / 60);
  const days = Math.floor(hours / 24);
  if (minutes < 1) return '今';
  if (minutes < 60) return `${minutes}分前`;
  if (hours < 24) return `${hours}時間前`;
  if (days < 7) return `${days}日前`;
  return then.toLocaleDateString('ja-JP');
}

function getSessionLastActivityTime(session: AgentSession, allRuns: Array<{ run: AgentRun }>): string | undefined {
  const sessionRuns = allRuns.filter((item) => item.run.sessionId === session.id);
  if (sessionRuns.length === 0) return undefined;
  const lastRun = sessionRuns[sessionRuns.length - 1]?.run;
  return lastRun?.finishedAt || lastRun?.startedAt;
}

function formatCredits(value?: number): string {
  return value === undefined ? '—' : value.toLocaleString('en-US', { maximumFractionDigits: 6 });
}

function formatCost(value?: number): string {
  return value === undefined ? '—' : `$${value.toFixed(6)}`;
}

function formatDuration(startedAt?: string, finishedAt?: string): string {
  if (!startedAt || !finishedAt) return '—';
  const milliseconds = Math.max(0, new Date(finishedAt).getTime() - new Date(startedAt).getTime());
  const seconds = Math.floor(milliseconds / 1000);
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

type TokenUsageKey = 'inputTokens' | 'cachedInputTokens' | 'outputTokens' | 'reasoningOutputTokens' | 'totalTokens';

function usageValue(usageData: TokenUsage | undefined, key: TokenUsageKey): string {
  return formatTokens(usageData?.[key]);
}

function providerUsageText(value: ProviderUsage | undefined): string {
  return value?.windows.map((window) => `${window.name} ${window.remainingPercent}%`).join(' · ') ?? '';
}

function formatResetLabel(resetLabel: string | undefined): string {
  if (!resetLabel) return '';
  const parsed = new Date(resetLabel);
  if (Number.isNaN(parsed.getTime())) return resetLabel;
  const zone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const formatted = new Intl.DateTimeFormat(undefined, {
    month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit', hour12: true,
  }).format(parsed);
  return `${formatted} (${zone})`;
}

async function openProviderUsageDetail() {
  if (!selected.value) return;
  providerUsageDetailOpen.value = true;
  providerUsageDetailLoading.value = true;
  providerUsageDetailError.value = '';
  try {
    allProviderUsage.value = await api.getAllProviderUsage(selected.value.id);
  } catch {
    providerUsageDetailError.value = 'Provider usage is unavailable.';
  } finally {
    providerUsageDetailLoading.value = false;
  }
}

function closeProviderUsageDetail() {
  providerUsageDetailOpen.value = false;
}

function formatApprovalRule(segment?: { command: string; argv: string[] }): string {
  if (segment?.argv.length) return segment.argv.map((value) => /\s|["']/.test(value) ? JSON.stringify(value) : value).join(' ');
  return segment?.command ?? '';
}

function defaultApprovalSegment(approval?: CommandApproval): { command: string; argv: string[] } | undefined {
  return approval?.segments.find((segment) => !segment.allowed) ?? approval?.segments[0];
}

function parseApprovalRule(value: string): string[] {
  const trimmed = value.trim();
  if (!trimmed) return [];
  if (trimmed.startsWith('[')) {
    const parsed = JSON.parse(trimmed) as unknown;
    if (!Array.isArray(parsed) || !parsed.every((item) => typeof item === 'string')) throw new Error('許可ルールは文字列のJSON配列で指定してください。');
    return parsed;
  }
  const tokens = trimmed.match(/"(?:\\.|[^"\\])*"|'[^']*'|\S+/g) ?? [];
  return tokens.map((token) => {
    if (token.startsWith('"')) return JSON.parse(token) as string;
    if (token.startsWith("'") && token.endsWith("'")) return token.slice(1, -1);
    return token;
  });
}

// Activity can move sessions across page boundaries, so refresh the loaded window from its start.
async function readSessionWindow(count: number, status: SessionStatusFilter, scope: { nodeId: string; workspace?: string }) {
  const sessions: AgentSession[] = [];
  let nextCursor: string | undefined;
  while (count > 0) {
    const limit = Math.min(count, 500);
    const page = await api.listSessions(nextCursor, limit, status, scope);
    sessions.push(...page.sessions);
    nextCursor = page.nextCursor;
    if (!nextCursor) break;
    count -= limit;
  }
  return { sessions, nextCursor: nextCursor ?? '' };
}

async function refreshSessions(reset = false) {
  const nodeId = selectedNodeId.value;
  const status = sessionStatusFilter.value;
  const request = ++localSessionListRequest;
  const previousCursor = nextSessionCursor.value;
  const count = reset ? sessionPageSize : Math.max(sessionPageSize, sessions.value.length);
  const page = await readSessionWindow(count, status, { nodeId });
  if (nodeId !== selectedNodeId.value || status !== sessionStatusFilter.value) return;
  if (request !== localSessionListRequest || (!reset && previousCursor !== nextSessionCursor.value)) return;
  sessions.value = page.sessions;
  nextSessionCursor.value = page.nextCursor;
  if (selected.value) {
    selected.value = sessions.value.find((item) => item.id === selected.value?.id) ?? selected.value;
  }
  await refreshUnreadSessions(page.sessions.slice(0, sessionPageSize));
  if (nodeContextReady) await refreshSessionSidebar(reset);
}

async function refreshRepositoryOptions() {
  if (!repositoryFilter) return;
  const request = ++repositoryOptionsRequest;
  const candidates = nodes.value.filter((node) => node.status === 'connected' && (showAllServers.value || node.id === selectedNodeId.value));
  const selection = repositoryFilter.selection.value;
  if (selection && !candidates.some((node) => node.id === selection.nodeId)) repositoryFilter.selection.value = null;
  const options = await Promise.all(candidates.map(async (node) => {
    try {
      const workspaces = await api.listSessionRepositories(node.id);
      return workspaces.map((workspace) => ({ nodeId: node.id, nodeName: node.name, workspace }));
    } catch {
      return repositoryFilter.options.value.filter((repository) => repository.nodeId === node.id);
    }
  }));
  if (request !== repositoryOptionsRequest) return;
  repositoryFilter.options.value = options.flat();
  const selected = repositoryFilter.selection.value;
  if (selected && !repositoryFilter.options.value.some((repository) => repository.nodeId === selected.nodeId && repository.workspace === selected.workspace)) {
    repositoryFilter.selection.value = null;
  }
}

async function refreshSessionSidebar(reset = false) {
  const query = repositoryQuery.value;
  if (!query) {
    if (showAllServers.value) await refreshAllServerSessions();
    return;
  }
  const request = ++repositorySessionListRequest;
  const previousCursor = repositoryNextCursor.value;
  const count = reset ? sessionPageSize : Math.max(sessionPageSize, repositorySessions.value.length);
  const page = await readSessionWindow(count, query.status, query.repository);
  if (query !== repositoryQuery.value || request !== repositorySessionListRequest) return;
  if (!reset && previousCursor !== repositoryNextCursor.value) return;
  repositorySessions.value = page.sessions;
  repositoryNextCursor.value = page.nextCursor;
  if (query.repository.nodeId === selectedNodeId.value) await refreshUnreadSessions(page.sessions.slice(0, sessionPageSize));
}

// ADR-009 Decision 5.1: refreshes the cross-server aggregate list. Kept
// deliberately simple (no cursor-based "load more" across nodes) — the
// endpoint itself just fans out and truncates to `limit`.
async function refreshAllServerSessions() {
  const request = ++aggregateSessionListRequest;
  const status = sessionStatusFilter.value;
  const response = await api.listAllSessions(100, status);
  if (request !== aggregateSessionListRequest || status !== sessionStatusFilter.value) return;
  allServerSessions.value = response.sessions;
  await refreshUnreadSessions(allServerSessions.value);
}

async function toggleShowAllServers() {
  localStorage.setItem(showAllServersKey, showAllServers.value ? '1' : '0');
  await act(async () => {
    await Promise.all([refreshSessionSidebar(true), refreshRepositoryOptions()]);
  });
}

function sessionDotStyle(status: AgentSession['status'], nodeId: string): { background: string; boxShadow: string } | undefined {
  if (status !== 'active') return undefined;
  const color = colorForNode(nodeId);
  return { background: color, boxShadow: `0 0 0 4px ${color}22` };
}

// Clicking a Session in the cross-server aggregate list hands off to the
// existing single-node switch (ADR-009 Decision 5.1's "the aggregate view
// is a launcher, not a second Chat implementation"): if the Session already
// belongs to the currently selected node, just open it directly; otherwise
// switch nodes first and let loadNodeContext (via pendingSessionId) open it
// once that node's own Session list has loaded.
async function openSessionListItem(item: SessionListItem) {
  if (!showAllServers.value || item.nodeId === selectedNodeId.value) {
    const local = sessions.value.find((session) => session.id === item.session.id) ?? item.session;
    await act(async () => {
      await selectSession(local);
    });
    return;
  }
  pendingSessionId = item.session.id;
  selectNode(item.nodeId);
}

async function refreshUnreadSessions(items: AgentSession[]) {
  const unread = new Set(unreadSessionIDs.value);
  await Promise.all(items.map(async (session) => {
    if (selected.value?.id === session.id) return;
    const readSequence = sessionReadSequences[session.id] ?? 0;
    try {
      const newEvents = await api.getEvents(session.id, readSequence);
      if (newEvents.some(isUnreadEvent)) unread.add(session.id);
    } catch {
      // A failed background check must not make the session list unusable.
    }
  }));
  unreadSessionIDs.value = unread;
}

function markSessionRead(sessionID: string, sequence: number) {
  sessionReadSequences[sessionID] = Math.max(sessionReadSequences[sessionID] ?? 0, sequence);
  localStorage.setItem(sessionReadSequenceKey, JSON.stringify(sessionReadSequences));
  const unread = new Set(unreadSessionIDs.value);
  unread.delete(sessionID);
  unreadSessionIDs.value = unread;
}

async function loadMoreSessions() {
  const cursor = sidebarNextCursor.value;
  if (!cursor || loadingMoreSessions.value) return;
  const query = repositoryQuery.value;
  const status = sessionStatusFilter.value;
  const nodeId = selectedNodeId.value;
  loadingMoreSessions.value = true;
  try {
    const page = await api.listSessions(cursor, sessionPageSize, status, query?.repository ?? { nodeId });
    if (query !== repositoryQuery.value || cursor !== sidebarNextCursor.value || status !== sessionStatusFilter.value) return;
    if (!query && nodeId !== selectedNodeId.value) return;
    const items = query ? repositorySessions : sessions;
    const nextCursor = query ? repositoryNextCursor : nextSessionCursor;
    const known = new Set(items.value.map((session) => session.id));
    items.value.push(...page.sessions.filter((session) => !known.has(session.id)));
    nextCursor.value = page.nextCursor ?? '';
    if (!query || query.repository.nodeId === selectedNodeId.value) await refreshUnreadSessions(page.sessions);
  } catch (cause) {
    handleFailure(cause);
  } finally {
    loadingMoreSessions.value = false;
  }
}

async function changeSessionStatusFilter() {
  localStorage.setItem(sessionStatusFilterKey, sessionStatusFilter.value);
  await act(async () => {
    await refreshSessions(true);
  });
}

async function selectSession(session: AgentSession) {
  eventStream?.stop();
  eventStream = undefined;
  selected.value = session;
  if (session.workspaceKind === 'directory' && activeSidePanel.value === 'git') {
    activeSidePanel.value = 'files';
    localStorage.setItem('maatgen.sidePanel', 'files');
  }
  selectedRunId.value = '';
  // The GitHub monitoring area (see Shell.vue/github/repository.ts) tracks
  // whichever repository the selected Session is backed by, so switching
  // sessions re-targets monitoring/Issue/PR without a separate picker.
  githubWorkspace.value = session.workspaceKind === 'directory' ? '' : session.workspace;
  const provider = providers.value.find((item) => item.id === session.agent);
  selectedModel.value = provider?.defaultModel && provider.models.includes(provider.defaultModel)
    ? provider.defaultModel
    : '';
  reasoningEffort.value = '';
  autoApprove.value = false;
  events.value = [];
  rawViewEventIds.value = new Set();
  copiedEventId.value = '';
  changes.value = emptyChangeSet(session.id);
  usage.value = emptySessionUsage(session.id);
  providerUsage.value = undefined;
  sourceStats.value = emptySourceStats(session.id);
  gitStatus.value = emptyGitStatus(session.id);
  gitError.value = '';
  commitMessage.value = '';
  approvals.value = [];
  approvalRule.value = '';
  activeRun.value = undefined;
  error.value = '';
  diagnostic.value = undefined;
  fileTree.value = [];
  fileTreeSessionId.value = '';
  fileTreeError.value = '';
  closeFileView();
  await refreshSelected(true);
  markSessionRead(session.id, events.value.at(-1)?.sequence ?? 0);
  // Counted once at session creation, so fetch it once here rather than on every poll.
  try {
    const stats = await api.getSourceStats(session.id);
    if (selected.value?.id === session.id) sourceStats.value = stats;
  } catch (cause) {
    handleFailure(cause);
  }
  if (selected.value?.id === session.id && selected.value.status === 'active') {
    startEventStream(session.id);
  }
  if (activeSidePanel.value === 'files') await loadFileTree();
  if (activeSidePanel.value === 'git') await loadGitStatus();
}

async function persistSelectedModel() {
  try {
    await api.setProviderModel(activeProvider.value, selectedModel.value);
    const provider = providers.value.find((item) => item.id === activeProvider.value);
    if (provider) provider.defaultModel = selectedModel.value;
  } catch (cause) {
    handleFailure(cause);
  }
}

async function refreshSelected(full = false) {
	if (!selected.value) return;
	const id = selected.value.id;
	const session = await api.getSession(id);
	const [newEvents, changeSet, sessionUsage, pendingApprovals] = await Promise.all([
		api.getEvents(id, full ? 0 : lastSequence.value),
		session.workspaceKind === 'directory' ? Promise.resolve(emptyChangeSet(id)) : api.getChanges(id),
    api.getUsage(id),
    api.listApprovals(id, true),
  ]);
  selected.value = session;
  if (full) events.value = newEvents;
  else events.value.push(...newEvents.filter((event) => event.sequence > lastSequence.value));
  restoreActiveRun(events.value);
  changes.value = changeSet;
  usage.value = sessionUsage;
  approvals.value = pendingApprovals;
  if (pendingApprovals[0] && !approvalRule.value) approvalRule.value = formatApprovalRule(defaultApprovalSegment(pendingApprovals[0]));
  updateDiagnosticFromEvents(newEvents);
  scrollTimelineToBottom();
  if (full) void refreshProviderUsage(id);
}

async function refreshSelectedState(sessionId: string) {
	const session = await api.getSession(sessionId);
	const [changeSet, sessionUsage, pendingApprovals] = await Promise.all([
		session.workspaceKind === 'directory' ? Promise.resolve(emptyChangeSet(sessionId)) : api.getChanges(sessionId),
    api.getUsage(sessionId),
    api.listApprovals(sessionId, true),
  ]);
  if (selected.value?.id !== sessionId) return;
  selected.value = session;
  changes.value = changeSet;
  usage.value = sessionUsage;
  approvals.value = pendingApprovals;
  approvalRule.value = formatApprovalRule(defaultApprovalSegment(pendingApprovals[0]));
  if (session.status !== 'active') {
    eventStream?.stop();
    eventStream = undefined;
  }
  await refreshSessions();
  void refreshProviderUsage(sessionId);
  if (activeSidePanel.value === 'git') await loadGitStatus();
}

async function refreshProviderUsage(sessionId: string) {
  try {
    const currentProviderUsage = await api.getProviderUsage(sessionId);
    if (selected.value?.id === sessionId) providerUsage.value = currentProviderUsage;
  } catch {
    // Provider usage is optional and must not block the session UI.
  }
}

function startEventStream(sessionId: string) {
  streamError.value = '';
  eventStream = createEventStream({
    api,
    sessionId,
    afterSequence: lastSequence.value,
    onState: (state) => {
      streamState.value = state;
      if (state === 'connected') streamError.value = '';
    },
    onError: (cause) => { streamError.value = cause.message; },
    onEvent: (event) => {
      if (selected.value?.id !== sessionId || event.sequence <= lastSequence.value) return;
      events.value.push(event);
      markSessionRead(sessionId, event.sequence);
      streamError.value = '';
      restoreActiveRun(events.value);
      updateDiagnosticFromEvents([event]);
      scrollTimelineToBottom();
      if (['change_detected', 'change_restored', 'run_completed', 'run_failed', 'run_cancelled', 'command_approval_requested', 'command_approval_decided'].includes(event.type)) {
        void refreshSelectedState(sessionId).catch((cause) => {
          handleFailure(cause);
        });
      }
    },
  });
  eventStream.start();
}

async function decideApproval(decision: ApprovalDecision) {
  if (!selected.value || !pendingApproval.value) return;
  await act(async () => {
    const requiresRule = ['allow_session', 'allow_permanent'].includes(decision);
    const request: ApprovalDecisionRequest = requiresRule
      ? { decision, ruleArgv: parseApprovalRule(approvalRule.value) }
      : { decision };
    await api.decideApproval(selected.value!.id, pendingApproval.value!.id, request);
    approvals.value = await api.listApprovals(selected.value!.id, true);
    approvalRule.value = formatApprovalRule(defaultApprovalSegment(approvals.value[0]));
  });
}

async function createSession() {
  const trimmedWorkspace = workspace.value.trim();
  if (!trimmedWorkspace) return;
  workspaceHistoryOpen.value = false;
  await act(async () => {
    const created = await api.createSession({ agent: newSessionProvider.value, workspace: trimmedWorkspace }, sessionHostId.value);
    rememberWorkspace(trimmedWorkspace);
    // Keep the workspace input value so the Repository path remains after creating a session.
    if (sessionHostId.value === selectedNodeId.value) {
      await refreshSessions(true);
      await selectSession(created);
    } else {
      await refreshSessionSidebar(true);
    }
    await refreshRepositoryOptions();
  });
}

async function sendPrompt() {
  if (!selected.value || !prompt.value.trim()) return;
  const message = prompt.value.trim();
  prompt.value = '';
  closeMentionList();
  await act(async () => {
    activeRun.value = await api.sendMessage(selected.value!.id, {
      message,
      ...(selectedModel.value ? { model: selectedModel.value } : {}),
      ...(reasoningEffort.value ? { reasoningEffort: reasoningEffort.value } : {}),
      ...(autoApprove.value ? { autoApprove: true } : {}),
    });
    await refreshSelected();
    await refreshSessions();
    scrollTimelineToBottom();
  });
}

function getCurrentMentionRange() {
  if (!textareaElement.value) return null;
  const value = textareaElement.value.value;
  const caret = textareaElement.value.selectionStart;
  const uptoCaret = value.slice(0, caret);
  const at = uptoCaret.lastIndexOf('@');
  if (at === -1) return null;
  const query = uptoCaret.slice(at + 1);
  if (/\s/.test(query)) return null;
  return { start: at, end: caret, query };
}

async function updateMentionList() {
  const range = getCurrentMentionRange();
  if (!range) { closeMentionList(); return; }
  if (mentionQuery.value !== range.query) mentionActiveIndex.value = 0;
  mentionQuery.value = range.query;
  if (mentionDebounceTimer.value) clearTimeout(mentionDebounceTimer.value);
  mentionDebounceTimer.value = window.setTimeout(async () => {
    if (!selected.value) return;
    try {
      mentionFiles.value = await api.searchWorkspaceFiles(selected.value.id, range.query);
      mentionVisible.value = true;
    } catch {
      mentionFiles.value = [];
      mentionVisible.value = false;
    }
  }, 120);
}

function closeMentionList() {
  mentionFiles.value = [];
  mentionActiveIndex.value = 0;
  mentionVisible.value = false;
  if (mentionDebounceTimer.value) clearTimeout(mentionDebounceTimer.value);
}

function applyMention(file: string) {
  if (!textareaElement.value) return;
  const range = getCurrentMentionRange();
  if (!range) return;
  const value = textareaElement.value.value;
  const insertion = '@' + file + ' ';
  textareaElement.value.value = value.slice(0, range.start) + insertion + value.slice(range.end);
  const caret = range.start + insertion.length;
  closeMentionList();
  nextTick(() => {
    textareaElement.value?.focus();
    textareaElement.value?.setSelectionRange(caret, caret);
  });
  prompt.value = textareaElement.value.value;
}

function handleMentionKeydown(event: KeyboardEvent) {
  if (!mentionVisible.value || !mentionFiles.value.length) return;
  if (event.key === 'ArrowDown') {
    event.preventDefault();
    mentionActiveIndex.value = (mentionActiveIndex.value + 1) % mentionFiles.value.length;
  } else if (event.key === 'ArrowUp') {
    event.preventDefault();
    mentionActiveIndex.value = (mentionActiveIndex.value - 1 + mentionFiles.value.length) % mentionFiles.value.length;
  } else if (event.key === 'Enter' || event.key === 'Tab') {
    event.preventDefault();
    applyMention(mentionFiles.value[mentionActiveIndex.value]!);
  } else if (event.key === 'Escape') {
    event.preventDefault();
    closeMentionList();
  }
}

async function cancelRun() {
  if (!activeRun.value) return;
  const runId = activeRun.value.id;
  await act(async () => {
    try {
      await api.cancelRun(runId);
    } catch (cause) {
      // Older Managers returned this conflict when the Run became terminal
      // just before the click reached them. It is still a successful stop.
      if (!(cause instanceof AgentApiError) || cause.code !== 'run_not_active') throw cause;
    }
    await refreshSelected();
    if (activeRun.value?.id === runId && !selected.value?.activeRunStatus) activeRun.value = undefined;
  });
}

async function closeSession() {
  if (!selected.value) return;
  await act(async () => {
    selected.value = await api.closeSession(selected.value!.id);
    eventStream?.stop();
    eventStream = undefined;
    await refreshSessions();
  });
}

async function reopenSession() {
  if (!selected.value) return;
  await act(async () => {
    selected.value = await api.reopenSession(selected.value!.id);
    await refreshSessions();
    startEventStream(selected.value!.id);
  });
}

async function restoreHunk(hunkId: string) {
  if (!selected.value) return;
  await act(async () => {
    changes.value = await api.restoreHunk(selected.value!.id, changes.value.checkpointId, hunkId);
  });
}

async function restoreFile(fileId: string) {
  if (!selected.value) return;
  await act(async () => {
    changes.value = await api.restoreFile(selected.value!.id, changes.value.checkpointId, fileId);
  });
}

async function restoreAll() {
  if (!selected.value || restorableChanges.value === 0) return;
  if (!window.confirm(`${restorableChanges.value}件の変更をRun開始時点へ戻しますか？`)) return;
  await act(async () => {
    changes.value = await api.restoreAllChanges(selected.value!.id, changes.value.checkpointId);
    selectedChangeId.value = '';
  });
}

async function commitGitChanges() {
  if (!selected.value || !commitMessage.value.trim()) return;
  await act(async () => {
    gitStatus.value = await api.commitGitChanges(selected.value!.id, commitMessage.value.trim());
    commitMessage.value = '';
    await refreshSelectedState(selected.value!.id);
  });
}

async function pushGitChanges() {
  if (!selected.value) return;
  await act(async () => {
    gitStatus.value = await api.pushGitChanges(selected.value!.id);
  });
}

async function openUsageSummary() {
  usageSummaryOpen.value = true;
  usageSummaryProvider.value = '';
  usageSummaryModel.value = '';
  showAiCredits.value = false;
  showTokens.value = false;
  await Promise.all([loadUsageSummaryProviders(), loadUsageSummaryModels(), loadUsageSummary()]);
}

function closeUsageSummary() {
  usageSummaryOpen.value = false;
}

async function loadUsageSummaryProviders() {
  try {
    usageSummaryProviders.value = await api.getUsageProviders();
  } catch (cause) {
    usageSummaryError.value = cause instanceof Error ? cause.message : String(cause);
  }
}

async function loadUsageSummaryModels() {
  try {
    usageSummaryModels.value = await api.getUsageModels(usageSummaryProvider.value || undefined);
  } catch (cause) {
    usageSummaryError.value = cause instanceof Error ? cause.message : String(cause);
  }
}

async function loadUsageSummary() {
  usageSummaryLoading.value = true;
  usageSummaryError.value = '';
  try {
    usageSummaryData.value = await api.getUsageSummary(usageSummaryGranularity.value, usageSummaryProvider.value || undefined, usageSummaryModel.value || undefined);
  } catch (cause) {
    usageSummaryError.value = cause instanceof Error ? cause.message : String(cause);
  } finally {
    usageSummaryLoading.value = false;
  }
}

async function act(action: () => Promise<void>) {
  busy.value = true;
  error.value = '';
  diagnostic.value = undefined;
  try {
    await action();
  } catch (cause) {
    handleFailure(cause);
  } finally {
    busy.value = false;
  }
}

function handleFailure(cause: unknown) {
  error.value = cause instanceof Error ? cause.message : String(cause);
  if (cause instanceof TypeError) {
    diagnostic.value = {
      kind: 'manager',
      title: 'Agent Managerに接続できません',
      message: 'npm run devでManagerを起動し、127.0.0.1:3100へ接続できることを確認してください。',
    };
  }
}

const cliDiagnostics: Record<string, { kind: 'codex' | 'claude' | 'copilot'; title: string; message: string }> = {
  codex_unavailable: {
    kind: 'codex',
    title: 'Codex CLIを利用できません',
    message: 'Codex CLIをインストールしてPATHを確認し、codex --versionが成功する状態にしてください。',
  },
  claude_unavailable: {
    kind: 'claude',
    title: 'Claude Code CLIを利用できません',
    message: 'Claude Code CLIをインストール・ログインしてPATHを確認し、claude --versionが成功する状態にしてください。',
  },
  copilot_unavailable: {
    kind: 'copilot',
    title: 'GitHub Copilot CLIを利用できません',
    message: 'GitHub Copilot CLIをインストール・ログインしてPATHを確認し、copilot --versionが成功する状態にしてください。',
  },
};

function updateDiagnosticFromEvents(items: SessionEvent[]) {
  const unavailable = items.find((event) => {
    const data = event.data as Record<string, unknown> | undefined;
    return event.type === 'run_failed' && String(data?.code) in cliDiagnostics;
  });
  if (unavailable) {
    const code = String((unavailable.data as Record<string, unknown> | undefined)?.code);
    diagnostic.value = cliDiagnostics[code];
  }
}

async function retryConnection() {
  await act(async () => {
    await refreshSessions(true);
    const target = selected.value
      ? sessions.value.find((session) => session.id === selected.value?.id)
      : sessions.value.find((session) => session.status === 'active') ?? sessions.value[0];
    if (target) await selectSession(target);
  });
}

function startSessionPolling() {
  sessionPollTimer = window.setInterval(() => {
    const node = selectedNode.value;
    if (!node || node.status === 'connected') {
      void refreshSessions().catch(handleFailure);
    } else {
      void refreshSessionSidebar().catch(handleFailure);
    }
    void refreshRepositoryOptions();
  }, 10_000);
}

onMounted(async () => {
  // Node relay (ADR-009 Decision 5): "?node=<id>" lets a reload or shared
  // link reopen on the same node. Fetch the node list first so an unknown
  // or offline node id falls back to the empty state below instead of
  // hitting a proxy 404 through the normal Session-loading path.
  await initializeNodes(api).catch(() => undefined);
  void refreshRepositoryOptions();
  if (!storedSessionHost || !nodes.value.some((node) => node.id === sessionHostId.value && node.status === 'connected')) {
    sessionHostId.value = selectedNodeId.value;
    localStorage.setItem(sessionHostKey, sessionHostId.value);
  }
  await act(() => loadSessionCreationContext(sessionHostId.value));
  const currentNode = nodes.value.find((node) => node.id === selectedNodeId.value);
  if (!currentNode || currentNode.status === 'connected') {
    await act(async () => {
      await loadWorkspaceContextForCurrentNode();
      // A GitHub monitoring event-history link (see GitHubEventsView.vue) opens
      // "?session=<id>" to jump straight to the Session it created/used
      // (ADR-007 section 7: reuse the normal Session detail screen, not a
      // separate view). Read this with the plain URL API, not vue-router's
      // useRoute(), so App.vue stays mountable without a router (existing
      // tests mount it standalone).
      const linkedSessionId = new URLSearchParams(window.location.search).get('session');
      const linkedSession = linkedSessionId ? await api.getSession(linkedSessionId).catch(() => undefined) : undefined;
      const firstActive = linkedSession ?? sessions.value.find((session) => session.status === 'active') ?? sessions.value[0];
      if (firstActive) await selectSession(firstActive);
    });
  }
  await refreshSessionSidebar().catch(() => undefined);
  startSessionPolling();
  nodeContextReady = true;
});

onBeforeUnmount(() => {
  repositoryOptionsRequest++;
  eventStream?.stop();
  window.clearInterval(sessionPollTimer);
  window.clearTimeout(copiedEventTimer);
  window.clearTimeout(viewingFileCopiedTimer);
});

watch(selectedNodeId, (nodeId) => {
  if (!nodeContextReady) return;
  void refreshRepositoryOptions();
  void loadNodeContext(nodeId);
});

watch(() => repositoryQuery.value?.repository, () => {
  repositorySessions.value = [];
  repositoryNextCursor.value = '';
  void refreshSessionSidebar(true).catch(handleFailure);
});

watch(() => selectedNode.value?.status, (status, previousStatus) => {
  if (!nodeContextReady || status !== 'connected' || previousStatus === 'connected') return;
  void loadNodeContext(selectedNodeId.value);
});

watch(usageSummaryProvider, () => {
  if (!usageSummaryOpen.value) return;
  usageSummaryModel.value = '';
  void loadUsageSummaryModels();
});

watch([usageSummaryGranularity, usageSummaryProvider, usageSummaryModel], () => {
  if (!usageSummaryOpen.value) return;
  showAiCredits.value = false;
  showTokens.value = false;
  void loadUsageSummary();
});
</script>

<template>
  <div class="app-shell">
    <header class="topbar">
      <div class="brand"><img src="/maat.png" class="brand-mark" alt="Maat"><span>maatgen</span></div>
      <div class="topbar-status">
        <button type="button" class="quiet-button usage-summary-button" @click="openUsageSummary">Usage Summary</button>
        <button
          type="button"
          class="provider-usage-summary"
          :disabled="!selected"
          :title="providerUsage?.fetchedAt"
          @click="openProviderUsageDetail"
        >{{ providerUsageText(providerUsage) }}</button>
        <label class="system-message-setting" title="コマンド実行やファイル編集のシステムメッセージを表示">
          <input v-model="showSystemMessages" type="checkbox" @change="toggleSystemMessages" />
          <span>System messages</span>
        </label>
        <div class="stream-state" :class="streamState" :title="streamError || `Event stream: ${streamLabel}`"><span />{{ streamLabel }}</div>
        <div class="run-state"><span class="status-dot" :class="{ working: activeRun }" />{{ statusLabel }}</div>
      </div>
    </header>

    <aside class="sidebar">
      <div class="section-heading session-section-heading">
        <div class="session-filter">
          <label class="all-servers-toggle" title="複数サーバのSessionをまとめて表示">
            <input v-model="showAllServers" type="checkbox" :disabled="busy" @change="toggleShowAllServers" />
            <span>全サーバ</span>
          </label>
          <select v-model="sessionStatusFilter" aria-label="Session status filter" :disabled="busy" @change="changeSessionStatusFilter">
            <option value="active">アクティブのみ</option>
            <option value="closed">終了済みのみ</option>
            <option value="all">すべて</option>
          </select>
          <span class="count">{{ displayedSessions.length }}</span>
        </div>
      </div>
      <form class="new-session" @submit.prevent="createSession">
        <div class="provider-fields">
          <label>Provider
            <select v-model="newSessionProvider" :disabled="busy || creationProviders.length < 2" @change="persistNewSessionProvider">
              <option v-for="provider in creationProviders" :key="provider.id" :value="provider.id">{{ provider.label }}</option>
            </select>
          </label>
          <label>Hostname
            <select aria-label="Hostname" :value="sessionHostId" :disabled="busy || nodes.length < 2" @change="selectSessionHost">
              <option v-for="node in nodes" :key="node.id" :value="node.id" :disabled="node.status !== 'connected'">{{ node.name }}</option>
            </select>
          </label>
        </div>
        <label for="workspace">Workspace path</label>
        <div class="field-row workspace-field-row">
          <div class="workspace-combobox">
            <input id="workspace" v-model="workspace" autocomplete="off" placeholder="C:/path/to/workspace" :disabled="busy" @keydown.esc="workspaceHistoryOpen = false" />
            <button type="button" class="workspace-history-toggle" :disabled="busy || workspaceHistory.length === 0" aria-label="Workspace pathの履歴を表示" :aria-expanded="workspaceHistoryOpen" aria-controls="workspace-history" @click="toggleWorkspaceHistory">▼</button>
            <ul v-if="workspaceHistoryOpen" id="workspace-history" class="workspace-history" role="listbox">
              <li v-for="path in workspaceHistory" :key="path" role="option" :title="path" @mousedown.prevent="selectWorkspaceHistory(path)">{{ path }}</li>
            </ul>
          </div>
          <button type="submit" class="icon-button" :disabled="busy || !workspace.trim() || selectedSessionHost?.status !== 'connected'" aria-label="Sessionを作成">＋</button>
        </div>
      </form>
      <nav class="session-list" aria-label="Session history">
        <button
          v-for="item in displayedSessions"
          :key="`${item.nodeId}:${item.session.id}`"
          class="session-item"
          :class="{ selected: selectedNodeId === item.nodeId && selected?.id === item.session.id }"
          @click="openSessionListItem(item)"
          :title="item.session.workspace"
        >
          <span class="session-title">{{ sessionTitle(item.session) }}</span>
          <span v-if="item.session.activeRunStatus === 'waiting_for_approval'" class="approval-mark" title="承認待ち">承認待ち</span>
          <span v-else-if="item.session.activeRunStatus === 'running'" class="running-mark" title="実行中">実行中</span>
          <span v-else-if="item.session.activeRunStatus === 'queued'" class="running-mark" title="待機中">待機中</span>
          <span v-if="unreadSessionIDs.has(item.session.id)" class="unread-mark" title="未読">未読</span>
          <span class="session-meta">
            <span class="mini-dot" :class="item.session.status" :style="sessionDotStyle(item.session.status, item.nodeId)" />{{ directoryName(item.session.workspace) }} · {{ item.session.agent }}<template v-if="item.nodeName"> · {{ item.nodeName }}</template>
          </span>
          <span class="session-time">{{ formatRelativeTime(item.session.updatedAt ?? item.session.createdAt) }}に更新</span>
        </button>
      </nav>
      <button v-if="sidebarNextCursor" class="load-more" :disabled="loadingMoreSessions" @click="loadMoreSessions">
        {{ loadingMoreSessions ? 'Loading…' : 'Load more' }}
      </button>
    </aside>

    <main class="conversation">
      <div v-if="selected" class="conversation-header">
        <div class="conversation-heading">
          <p class="eyebrow">{{ isDirectoryWorkspace ? 'LIMITED DIRECTORY SESSION' : 'DIRECT REPOSITORY SESSION' }}<template v-if="selectedNodeId !== 'local'"> · {{ selectedNode?.name ?? selectedNodeId }}</template></p>
          <h1 :title="sessionTitle(selected)">{{ sessionTitle(selected) }}</h1>
          <p class="path" :title="selected.workspace">{{ selected.workspace }}</p>
        </div>
        <div class="session-actions">
          <button v-if="isActive" class="quiet-button" :disabled="busy || !!activeRun" @click="closeSession">Close session</button>
          <button v-if="isClosed" class="quiet-button" :disabled="busy" @click="reopenSession">Reopen session</button>
        </div>
      </div>

      <section v-if="diagnostic" class="diagnostic-card" :class="diagnostic.kind" role="alert">
        <div><strong>{{ diagnostic.title }}</strong><p>{{ diagnostic.message }}</p></div>
        <button v-if="!['codex', 'claude', 'copilot'].includes(diagnostic.kind)" :disabled="busy" @click="retryConnection">再試行</button>
      </section>
      <div v-else-if="error" class="error-banner" role="alert">{{ error }}</div>

       <section v-if="selected && viewingFilePath" class="file-view" aria-live="polite">
         <header class="file-view-header">
           <div>
             <p class="eyebrow">FILE</p>
             <h2>{{ viewingFilePath }}</h2>
           </div>
           <div class="file-view-actions">
             <button
               v-if="viewingFileContent && !viewingFileContent.binary && viewingFileIsMarkdown"
               type="button"
               class="file-view-action-button"
               @click="viewingFileRaw = !viewingFileRaw"
             >
               {{ viewingFileRaw ? 'Markdown' : 'Raw' }}
             </button>
             <button
               v-if="viewingFileContent && !viewingFileContent.binary"
               type="button"
               class="file-view-action-button"
               :class="{ copied: viewingFileCopied }"
               @click="copyViewingFile"
             >
               {{ viewingFileCopied ? 'Copied' : 'Copy' }}
             </button>
             <button type="button" class="quiet-button" @click="closeFileView">チャットに戻る</button>
           </div>
         </header>
         <div class="file-view-body">
           <div v-if="viewingFileLoading" class="empty-state compact">
             <span class="empty-symbol">⌁</span>
             <p>読み込み中…</p>
           </div>
           <div v-else-if="viewingFileError" class="error-banner" role="alert">{{ viewingFileError }}</div>
           <div v-else-if="viewingFileContent?.binary" class="empty-state compact">
             <span class="empty-symbol">◇</span>
             <p>バイナリファイルは表示できません</p>
           </div>
           <div v-else-if="viewingFileIsMarkdown && !viewingFileRaw" class="markdown-body file-view-markdown" v-html="viewingFileHtml" />
           <pre v-else class="file-view-source">{{ viewingFileContent?.content }}</pre>
           <p v-if="viewingFileContent?.truncated" class="file-view-truncated">ファイルサイズが大きいため、一部のみ表示しています。</p>
         </div>
       </section>

       <section v-else-if="selected && !selectedRunId" ref="timelineElement" class="timeline" aria-live="polite">
        <div v-if="visibleEvents.length === 0" class="empty-state compact">
          <span class="empty-symbol">⌁</span>
          <h2>{{ providerLabel }}に最初の指示を送る</h2>
          <p v-if="isDirectoryWorkspace">対象Directoryを直接編集します。Git checkpoint、差分表示、Restore、GitHub連携は利用できません。</p>
          <p v-else>対象Repositoryを直接編集します。各Run開始前にcheckpointを作成します。</p>
        </div>
        <article v-for="event in visibleEvents" :key="event.id" class="event" :class="eventKind(event)">
          <div class="event-label">{{ eventLabel(event) }}</div>
          <div
            v-if="(event.type === 'assistant_message' || event.type === 'reasoning_summary') && !rawViewEventIds.has(event.id)"
            class="event-body markdown-body"
            v-html="eventHtml(event)"
          />
          <div v-else-if="event.type === 'assistant_message' || event.type === 'reasoning_summary'" class="event-body event-body-raw">{{ eventText(event) }}</div>
          <div v-else class="event-body">{{ eventText(event) }}</div>
          <div v-if="event.type === 'assistant_message' && isFinalAssistantMessage(event)" class="event-actions">
            <button type="button" class="event-action-button" @click="toggleRawView(event.id)">
              {{ rawViewEventIds.has(event.id) ? 'Markdown' : 'Raw' }}
            </button>
            <button type="button" class="event-action-button" :class="{ copied: copiedEventId === event.id }" @click="copyEventText(event)">
              {{ copiedEventId === event.id ? 'Copied' : 'Copy' }}
            </button>
          </div>
          <time>{{ new Date(event.timestamp).toLocaleTimeString('ja-JP', { hour: '2-digit', minute: '2-digit' }) }}</time>
        </article>
         <div v-if="activeRun" class="thinking"><span /><span /><span /> {{ activeRun.status === 'queued' ? 'リポジトリの空きを待っています' : `${providerLabel} is working` }}</div>
       </section>

       <section v-else-if="selectedRunEntry" class="run-detail" aria-live="polite">
         <header class="run-detail-header">
           <div>
             <p class="eyebrow">RUN DETAIL</p>
             <h2>{{ selectedRunEntry.run.status }} · {{ selectedRunEntry.run.id }}</h2>
             <p>{{ new Date(selectedRunEntry.run.startedAt ?? '').toLocaleString('ja-JP') }} · {{ formatDuration(selectedRunEntry.run.startedAt, selectedRunEntry.run.finishedAt) }}</p>
           </div>
           <button type="button" class="quiet-button" @click="closeRunDetail">チャットに戻る</button>
         </header>

         <div class="run-detail-scroll">
           <article class="run-detail-card run-prompt-card">
             <span class="detail-label">Prompt</span>
             <p>{{ selectedRunEntry.run.prompt }}</p>
           </article>
           <div class="run-detail-metrics">
             <article><span>Actual model</span><strong>{{ selectedRunEntry.usage?.actualModel ?? '—' }}</strong></article>
             <article><span>Exit code</span><strong>{{ selectedRunEntry.run.exitCode ?? '—' }}</strong></article>
             <article><span>Cost</span><strong>{{ formatCost(selectedRunEntry.usage?.costUsd) }}</strong></article>
           </div>
           <article class="run-detail-card">
             <h3>Usage</h3>
             <div v-if="activeProvider === 'copilot'" class="detail-token-grid">
               <div><span>AI credits</span><strong>{{ formatCredits(selectedRunEntry.usage?.aiCredits) }}</strong></div>
             </div>
             <div v-else class="detail-token-grid">
               <div><span>Input</span><strong>{{ usageValue(selectedRunEntry.usage, 'inputTokens') }}</strong></div>
               <div><span>Cached input</span><strong>{{ usageValue(selectedRunEntry.usage, 'cachedInputTokens') }}</strong></div>
               <div><span>Output</span><strong>{{ usageValue(selectedRunEntry.usage, 'outputTokens') }}</strong></div>
               <div><span>Reasoning output</span><strong>{{ usageValue(selectedRunEntry.usage, 'reasoningOutputTokens') }}</strong></div>
               <div><span>Total</span><strong>{{ usageValue(selectedRunEntry.usage, 'totalTokens') }}</strong></div>
             </div>
           </article>
           <article class="run-detail-card">
             <h3>Commands <span>{{ selectedRunCommands.length }}</span></h3>
             <div v-if="selectedRunCommands.length" class="command-list">
               <div v-for="command in selectedRunCommands" :key="command.id" class="command-detail">
                  <div class="command-detail-header"><code>{{ command.command || 'Tool execution' }}</code><span>{{ command.status ?? '—' }}{{ command.exitCode !== undefined ? ` · exit ${command.exitCode}` : '' }}</span></div>
                 <pre v-if="command.output || command.error">{{ command.error || command.output }}</pre>
               </div>
             </div>
             <p v-else class="detail-empty">このRunで実行されたコマンドはありません。</p>
           </article>
           <article v-if="selectedRunEvents.length" class="run-detail-card">
             <h3>Events <span>{{ selectedRunEvents.length }}</span></h3>
             <div class="run-event-list">
               <div v-for="event in selectedRunEvents" :key="event.id"><time>{{ new Date(event.timestamp).toLocaleTimeString('ja-JP', { hour: '2-digit', minute: '2-digit', second: '2-digit' }) }}</time><span>{{ event.type.replaceAll('_', ' ') }}</span></div>
             </div>
           </article>
         </div>
       </section>

      <section v-else-if="selectedNode && selectedNode.status !== 'connected'" class="empty-state hero">
        <span class="empty-symbol">⚠</span>
        <h1>{{ selectedNode.name }}は現在オフラインです</h1>
        <p>このノードは現在接続されていません。接続され次第、Session一覧を表示します。</p>
      </section>

      <section v-else class="empty-state hero">
        <span class="empty-symbol">⌘</span>
        <h1>Repositoryから始めましょう</h1>
        <p>左側にGit repositoryのパスを入力して、新しいSessionを作成します。</p>
      </section>

       <form v-if="selected && isActive && !selectedRunId" class="composer" @submit.prevent="sendPrompt">
        <div class="textarea-wrapper">
          <textarea ref="textareaElement" v-model="prompt" rows="1" :placeholder="`${providerLabel}に変更内容を伝える… (@でファイルを指定)`" :disabled="busy || !!activeRun" @keydown.ctrl.enter="sendPrompt" @input="updateMentionList" @click="updateMentionList" @keyup="(e) => ['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key) && updateMentionList()" @keydown="handleMentionKeydown" />
          <ul v-if="mentionVisible" class="mention-list">
            <li v-if="!mentionFiles.length" class="mention-empty">一致するファイルがありません</li>
            <li v-for="(file, index) in mentionFiles" :key="file" :class="['mention-item', { active: index === mentionActiveIndex }]" @mousedown.prevent="applyMention(file)">{{ file }}</li>
          </ul>
        </div>
        <div class="composer-actions">
          <div class="run-options">
            <span>{{ providerLabel }}</span>
            <select v-model="selectedModel" :disabled="busy || !!activeRun" aria-label="Model" @change="persistSelectedModel">
              <option value="">Default model</option>
              <option v-for="model in availableModels" :key="model" :value="model">{{ model }}</option>
            </select>
            <select v-model="reasoningEffort" :disabled="busy || !!activeRun" aria-label="Reasoning effort">
              <option v-for="option in reasoningEffortOptions" :key="option.value || 'default-effort'" :value="option.value">Effort: {{ option.label }}</option>
            </select>
            <label class="github-checkbox">
              <input v-model="autoApprove" type="checkbox" :disabled="busy || !!activeRun" aria-label="自動承認" />
              自動承認
            </label>
            <span v-if="selectedModelPricing" class="model-pricing">${{ selectedModelPricing.inputPerMillion % 1 === 0 ? selectedModelPricing.inputPerMillion.toFixed(0) : selectedModelPricing.inputPerMillion.toFixed(2) }}/${{ selectedModelPricing.outputPerMillion % 1 === 0 ? selectedModelPricing.outputPerMillion.toFixed(0) : selectedModelPricing.outputPerMillion.toFixed(2) }}/MTok</span>
          </div>
          <button v-if="activeRun" type="button" class="stop-button" :disabled="busy" aria-label="処理を停止" @click="cancelRun">停止</button>
          <button v-else type="submit" class="send-button" :disabled="busy || !prompt.trim()">Run {{ providerLabel }} <span>↗</span></button>
        </div>
      </form>
    </main>

    <aside class="changes-panel">
      <div class="side-panel-tabs" role="tablist" aria-label="詳細パネル">
        <button id="usage-tab" type="button" role="tab" :aria-selected="activeSidePanel === 'usage'" :class="{ selected: activeSidePanel === 'usage' }" @click="selectSidePanel('usage')">
          Usage <span class="tab-count">{{ usage.runs.length }}</span>
        </button>
        <button id="changes-tab" type="button" role="tab" :aria-selected="activeSidePanel === 'changes'" :class="{ selected: activeSidePanel === 'changes' }" :disabled="isDirectoryWorkspace" @click="selectSidePanel('changes')">
          Changes <span class="tab-count">{{ changes.files.length }}</span>
        </button>
        <button id="source-stats-tab" type="button" role="tab" :aria-selected="activeSidePanel === 'sourceStats'" :class="{ selected: activeSidePanel === 'sourceStats' }" @click="selectSidePanel('sourceStats')">
          Source
        </button>
        <button id="files-tab" type="button" role="tab" :aria-selected="activeSidePanel === 'files'" :class="{ selected: activeSidePanel === 'files' }" @click="selectSidePanel('files')">
          Files
        </button>
        <button id="git-tab" type="button" role="tab" :aria-selected="activeSidePanel === 'git'" :class="{ selected: activeSidePanel === 'git' }" :disabled="isDirectoryWorkspace" @click="selectSidePanel('git')">
          Git
        </button>
      </div>
      <div v-if="activeSidePanel === 'usage'" id="usage-panel" class="usage-section" role="tabpanel" aria-labelledby="usage-tab">
        <div class="section-heading">
          <span>Usage</span><span class="count accent">{{ usage.runs.length }}</span>
        </div>
        <div class="usage-summary">
          <template v-if="activeProvider === 'copilot'">
            <div class="usage-total usage-total-with-cost">
              <div><span>AI credits</span><strong>{{ formatCredits(usage.summary.aiCredits) }}</strong></div>
              <div><span>Cost</span><strong>{{ formatCost(usage.summary.costUsd) }}</strong></div>
            </div>
          </template>
          <template v-else>
            <div><span>Input</span><strong>{{ formatTokens(usage.summary.inputTokens) }}</strong></div>
            <div><span>Cached</span><strong>{{ formatTokens(usage.summary.cachedInputTokens) }}</strong></div>
            <div><span>Output</span><strong>{{ formatTokens(usage.summary.outputTokens) }}</strong></div>
            <div><span>Reasoning</span><strong>{{ formatTokens(usage.summary.reasoningOutputTokens) }}</strong></div>
            <div class="usage-total usage-total-with-cost">
              <div><span>Total</span><strong>{{ formatTokens(usage.summary.totalTokens) }}</strong></div>
              <div><span>Cost</span><strong>{{ formatCost(usage.summary.costUsd) }}</strong></div>
            </div>
          </template>
        </div>
        <div v-if="usage.runs.length" class="usage-run-list">
             <button v-for="entry in usage.runs" :key="entry.run.id" type="button" class="usage-run" :class="{ selected: selectedRunId === entry.run.id }" @click="selectRun(entry.run.id)">
            <div class="usage-run-header">
              <span :class="['usage-status', entry.run.status]">{{ entry.run.status }}</span>
              <time>{{ new Date(entry.run.finishedAt ?? entry.run.startedAt ?? '').toLocaleTimeString('ja-JP', { hour: '2-digit', minute: '2-digit' }) }}</time>
            </div>
            <p>{{ entry.run.prompt }}</p>
            <div v-if="activeProvider === 'copilot'" class="usage-run-values">
              <span>Actual model {{ entry.usage?.actualModel ?? '—' }}</span>
              <div class="usage-run-value-with-cost">
                <span>AI credits {{ formatCredits(entry.usage?.aiCredits) }}</span>
                <span>Cost {{ formatCost(entry.usage?.costUsd) }}</span>
              </div>
            </div>
            <div v-else class="usage-run-values">
              <span>Actual model {{ entry.usage?.actualModel ?? '—' }}</span>
              <div class="usage-run-value-with-cost">
                <span>Total {{ usageValue(entry.usage, 'totalTokens') }}</span>
                <span>Cost {{ formatCost(entry.usage?.costUsd) }}</span>
              </div>
            </div>
             </button>
        </div>
        <div v-else class="usage-empty">RunごとのUsageはまだありません。</div>
      </div>
      <div v-else-if="activeSidePanel === 'changes'" id="changes-panel" class="changes-section" role="tabpanel" aria-labelledby="changes-tab">
      <div class="section-heading">
        <span>Changes</span><span class="count accent">{{ changes.files.length }}</span>
      </div>
      <div v-if="changes.files.length" class="bulk-restore">
        <span>{{ restorableChanges }} restorable</span>
        <div>
          <button :disabled="busy || !isActive || restorableChanges === 0" class="restore-all-button" @click="restoreAll">Restore all</button>
        </div>
      </div>
      <div v-if="changes.files.length" class="change-list">
        <button v-for="file in changes.files" :key="file.id" type="button" class="change-card" @click="selectedChangeId = file.id">
          <div class="change-title"><span :class="['kind', file.kind]">{{ file.kind.slice(0, 1).toUpperCase() }}</span><span>{{ changePath(file) }}</span></div>
          <div class="change-meta">{{ file.restoreMode }} restore · {{ file.hunks.length }} hunk{{ file.hunks.length === 1 ? '' : 's' }}</div>
          <div v-for="hunk in file.hunks" :key="hunk.id" class="hunk-preview">
            <span>-{{ hunk.oldStart }},{{ hunk.oldLines }}</span><span>+{{ hunk.newStart }},{{ hunk.newLines }}</span>
          </div>
        </button>
      </div>
      <div v-else class="no-changes"><span>◇</span><p>{{ isDirectoryWorkspace ? '制限付きDirectoryでは変更を追跡しません' : '変更はまだありません' }}</p><small v-if="!isDirectoryWorkspace">Run完了後にGit差分が表示されます。</small></div>
      </div>
      <div v-else-if="activeSidePanel === 'sourceStats'" id="source-stats-panel" class="source-stats-section" role="tabpanel" aria-labelledby="source-stats-tab">
        <div class="section-heading">
         <span>Source</span><span class="count accent">{{ sourceStats.total.files }}</span>
        </div>
        <div v-if="sourceStats.languages.length" class="usage-summary">
          <div><span>Files</span><strong>{{ formatTokens(sourceStats.total.files) }}</strong></div>
          <div><span>Code</span><strong>{{ formatTokens(sourceStats.total.code) }}</strong></div>
        </div>
        <div v-if="sourceStats.languages.length" class="source-stats-list">
          <div v-for="language in sourceStats.languages" :key="language.language" class="source-stats-row">
            <span class="source-stats-language">{{ language.language }}</span>
            <span class="source-stats-files">{{ formatTokens(language.files) }} files</span>
            <span class="source-stats-code">{{ formatTokens(language.code) }} code</span>
          </div>
        </div>
        <div v-else class="no-changes"><span>◇</span><p>Source stats have not been measured yet</p><small>Files tracked by Git are not counted, or cloc is not installed, or measurement is still in progress.</small></div>
      </div>
      <div v-else-if="activeSidePanel === 'files'" id="files-panel" class="files-section" role="tabpanel" aria-labelledby="files-tab">
        <div class="section-heading">
          <span>Files</span><span class="count accent">{{ fileTree.length }}</span>
        </div>
        <div v-if="fileTreeLoading" class="no-changes"><span>◇</span><p>読み込み中…</p></div>
        <div v-else-if="fileTreeError" class="error-banner" role="alert">{{ fileTreeError }}</div>
        <FileTree v-else-if="fileTree.length" :nodes="fileTree" :selected-path="viewingFilePath" :load-children="loadWorkspaceDirectory" @select="openWorkspaceFile" />
        <div v-else class="no-changes"><span>◇</span><p>ファイルがありません</p></div>
      </div>
      <div v-else id="git-panel" class="git-section" role="tabpanel" aria-labelledby="git-tab">
        <div class="section-heading git-heading">
          <span>Git</span>
          <button type="button" class="git-refresh" :disabled="gitLoading || busy" @click="loadGitStatus">Refresh</button>
        </div>
        <div v-if="gitLoading" class="no-changes"><span>◇</span><p>Gitの状態を読み込み中…</p></div>
        <div v-else-if="gitError" class="error-banner" role="alert">{{ gitError }}</div>
        <div v-else class="git-panel-content">
          <div class="git-branch-card">
            <strong>{{ gitStatus.branch || 'Detached HEAD' }}</strong>
            <span v-if="gitStatus.upstream">{{ gitStatus.upstream }}</span>
            <span v-else-if="gitStatus.remoteName">{{ gitStatus.remoteName }}（未追跡）</span>
            <span v-else>remoteなし</span>
            <div><span>↑ {{ gitStatus.ahead }} ahead</span><span>↓ {{ gitStatus.behind }} behind</span></div>
            <small v-if="gitStatus.remoteUrl" :title="gitStatus.remoteUrl">{{ gitStatus.remoteUrl }}</small>
          </div>
          <form class="git-commit" @submit.prevent="commitGitChanges">
            <input v-model="commitMessage" type="text" maxlength="500" placeholder="Commit message" aria-label="Commit message" :disabled="busy || !!activeRun" />
            <button type="submit" :disabled="busy || !!activeRun || !commitMessage.trim() || !gitStatus.files.length">Commit all</button>
            <button type="button" :disabled="busy || !!activeRun || !gitStatus.branch || !gitStatus.remoteName" @click="pushGitChanges">Push</button>
          </form>
          <div v-if="gitStatus.files.length" class="git-file-list">
            <div v-for="file in gitStatus.files" :key="file.path" class="git-file-row">
              <span :class="['git-file-kind', gitFileStatus(file)]">{{ gitFileStatus(file) }}</span>
              <span><strong>{{ file.path }}</strong><small v-if="file.originalPath">from {{ file.originalPath }}</small></span>
              <span class="git-file-state"><em v-if="file.indexStatus">staged {{ file.indexStatus }}</em><em v-if="file.worktreeStatus">working {{ file.worktreeStatus }}</em></span>
            </div>
          </div>
          <div v-else class="no-changes"><span>◇</span><p>Working Treeはクリーンです</p><small>remoteとの差分は上のahead / behindで確認できます。</small></div>
        </div>
      </div>
    </aside>

    <div v-if="pendingApproval" class="approval-backdrop">
      <section class="approval-dialog" role="dialog" aria-modal="true" aria-labelledby="approval-title">
        <header class="approval-header">
          <div>
            <p class="eyebrow">COMMAND APPROVAL</p>
            <h2 id="approval-title">コマンドの実行を許可しますか？</h2>
          </div>
          <span :class="['risk-badge', pendingApproval.risk ?? 'unknown']">{{ pendingApproval.risk ?? '未判定' }}</span>
        </header>
        <pre class="approval-command"><code>{{ pendingApproval.command }}</code></pre>
        <p v-if="pendingApproval.summary" class="approval-summary">{{ pendingApproval.summary }}</p>
        <ul v-if="pendingApproval.factors.length" class="approval-factors">
          <li v-for="factor in pendingApproval.factors" :key="factor">{{ factor }}</li>
        </ul>
        <div class="approval-segments">
          <span v-for="segment in pendingApproval.segments" :key="segment.index">
            <strong>{{ segment.index + 1 }}</strong>
            <code>{{ segment.command }}</code>
            <em :class="['segment-status', segment.allowed ? 'allowed' : 'pending']">{{ segment.allowed ? '承認済み' : '未承認' }}</em>
          </span>
        </div>
        <label class="approval-rule">
          許可ルール（引数ごとに空白で区切り、<code>*</code>を使用可能）
          <input v-model="approvalRule" type="text" autocomplete="off" spellcheck="false">
        </label>
        <div v-if="error" class="error-banner" role="alert">{{ error }}</div>
        <div class="approval-actions">
          <button type="button" class="deny-button" :disabled="busy" @click="decideApproval('deny')">不許可</button>
          <button type="button" :disabled="busy" @click="decideApproval('allow_once')">今回のみ許可</button>
          <button type="button" :disabled="busy || !approvalRule.trim()" @click="decideApproval('allow_session')">セッション中許可</button>
          <button type="button" class="primary-approval" :disabled="busy || !approvalRule.trim()" @click="decideApproval('allow_permanent')">永続的に許可</button>
        </div>
      </section>
    </div>

    <div v-if="selectedChange" class="diff-backdrop" @click.self="selectedChangeId = ''">
      <section class="diff-dialog" role="dialog" aria-modal="true" :aria-label="`${changePath(selectedChange)} の差分`">
        <header class="diff-header">
          <div>
            <p class="eyebrow">CHECKPOINT DIFF</p>
            <h2>{{ changePath(selectedChange) }}</h2>
            <p>{{ selectedChange.kind }} · {{ restoreTargetStatus(selectedChange) }}</p>
          </div>
          <button class="close-dialog" aria-label="差分を閉じる" @click="selectedChangeId = ''">×</button>
        </header>

        <div class="diff-body">
          <article v-for="hunk in selectedChange.hunks" :key="hunk.id" class="diff-hunk">
            <div class="hunk-header">
              <code>@@ -{{ hunk.oldStart }},{{ hunk.oldLines }} +{{ hunk.newStart }},{{ hunk.newLines }} @@</code>
              <span :class="['restore-badge', hunk.status]">{{ restoreTargetStatus(hunk) }}</span>
            </div>
            <div class="diff-columns">
              <div class="diff-side removed"><span>Original</span><pre>{{ hunk.originalText || '∅' }}</pre></div>
              <div class="diff-side added"><span>Modified</span><pre>{{ hunk.modifiedText || '∅' }}</pre></div>
            </div>
            <div v-if="hunk.status !== 'restored' && isActive" class="restore-actions">
              <button class="restore-button" :disabled="busy" @click="restoreHunk(hunk.id)">Restore hunk</button>
            </div>
          </article>

          <article v-if="selectedChange.hunks.length === 0" class="file-restore">
            <div v-if="selectedChange.original !== undefined || selectedChange.modified !== undefined" class="diff-columns">
              <div class="diff-side removed"><span>Original</span><pre>{{ selectedChange.original || '∅' }}</pre></div>
              <div class="diff-side added"><span>Modified</span><pre>{{ selectedChange.modified || '∅' }}</pre></div>
            </div>
            <div v-else class="binary-notice">Binary、rename、またはfile mode変更です。File単位でcheckpointへ戻せます。</div>
            <div v-if="selectedChange.status !== 'restored' && isActive" class="restore-actions">
              <button class="restore-button" :disabled="busy" @click="restoreFile(selectedChange.id)">Restore file</button>
            </div>
          </article>
        </div>
      </section>
    </div>
  </div>

  <div v-if="usageSummaryOpen" class="usage-summary-overlay" @click.self="closeUsageSummary">
    <div class="usage-summary-modal" role="dialog" aria-modal="true" aria-label="Usage Summary">
      <header class="usage-summary-modal-header">
        <h2>Usage Summary</h2>
        <button type="button" class="icon-button" aria-label="閉じる" @click="closeUsageSummary">×</button>
      </header>
      <div class="usage-summary-controls">
        <div class="usage-summary-granularity" role="tablist" aria-label="集計期間">
          <button
            v-for="option in (['day', 'week', 'month'] as const)"
            :key="option"
            type="button"
            role="tab"
            :aria-selected="usageSummaryGranularity === option"
            :class="{ selected: usageSummaryGranularity === option }"
            @click="usageSummaryGranularity = option"
          >{{ option === 'day' ? '日次' : option === 'week' ? '週次' : '月次' }}</button>
        </div>
        <div class="usage-summary-filters">
          <label class="usage-summary-model-filter">
            Provider
            <select v-model="usageSummaryProvider">
              <option value="">All providers</option>
              <option v-for="provider in usageSummaryProviders" :key="provider" :value="provider">{{ provider }}</option>
            </select>
          </label>
          <label class="usage-summary-model-filter">
            Model
            <select v-model="usageSummaryModel">
              <option value="">All models</option>
              <option v-for="model in usageSummaryModels" :key="model" :value="model">{{ model }}</option>
            </select>
          </label>
        </div>
      </div>
      <div v-if="usageSummaryError" class="error-banner" role="alert">{{ usageSummaryError }}</div>
      <div v-else-if="usageSummaryLoading" class="usage-summary-loading">読み込み中…</div>
      <div v-else class="usage-summary-charts">
        <UsageBarChart title="Cost (USD)" :periods="usageSummaryCostPeriods" :series="usageSeries" :format-value="formatCost" />
        <div v-if="usageSummaryHasCredits || usageSummaryHasTokens" class="usage-summary-secondary-toggles">
          <button v-if="usageSummaryHasCredits" type="button" class="usage-summary-credits-toggle" @click="showAiCredits = !showAiCredits">
            {{ showAiCredits ? 'AI Creditsを隠す' : 'AI Credits表示' }}
          </button>
          <button v-if="usageSummaryHasTokens" type="button" class="usage-summary-credits-toggle" @click="showTokens = !showTokens">
            {{ showTokens ? 'トークン数を隠す' : 'トークン数表示' }}
          </button>
        </div>
        <UsageBarChart v-if="showAiCredits" compact title="AI Credits" :periods="usageSummaryCreditsPeriods" :series="usageSeries" :format-value="formatCredits" />
        <template v-if="showTokens">
          <div class="usage-summary-token-mode" role="tablist" aria-label="トークン内訳の軸">
            <button type="button" role="tab" :aria-selected="tokenChartMode === 'series'" :class="{ selected: tokenChartMode === 'series' }" @click="tokenChartMode = 'series'">Provider別</button>
            <button type="button" role="tab" :aria-selected="tokenChartMode === 'type'" :class="{ selected: tokenChartMode === 'type' }" @click="tokenChartMode = 'type'">種別</button>
          </div>
          <UsageBarChart compact title="Tokens" :periods="activeTokenPeriods" :series="activeTokenSeries" :format-value="formatTokens" />
        </template>
      </div>
    </div>
  </div>

  <div v-if="providerUsageDetailOpen" class="usage-summary-overlay" @click.self="closeProviderUsageDetail">
    <div class="usage-summary-modal provider-usage-detail-modal" role="dialog" aria-modal="true" aria-label="Provider Usage">
      <header class="usage-summary-modal-header">
        <h2>Provider Usage</h2>
        <button type="button" class="icon-button" aria-label="閉じる" @click="closeProviderUsageDetail">×</button>
      </header>
      <div v-if="providerUsageDetailError" class="error-banner" role="alert">{{ providerUsageDetailError }}</div>
      <div v-else-if="providerUsageDetailLoading" class="usage-summary-loading">読み込み中…</div>
      <div v-else-if="!allProviderUsage.length" class="usage-summary-loading">使用量を取得できませんでした。</div>
      <div v-else class="provider-usage-detail-list">
        <article v-for="entry in allProviderUsage" :key="entry.provider" class="provider-usage-detail-card">
          <h3>{{ entry.provider }}</h3>
          <ul>
            <li v-for="window in entry.windows" :key="window.name">
              <span class="provider-usage-detail-name">{{ window.name }}</span>
              <span class="provider-usage-detail-percent">{{ window.remainingPercent }}% remaining</span>
              <span v-if="window.resetLabel" class="provider-usage-detail-reset">resets {{ formatResetLabel(window.resetLabel) }}</span>
            </li>
          </ul>
        </article>
      </div>
    </div>
  </div>

</template>
