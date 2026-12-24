import { afterEach, describe, expect, it, vi } from 'vitest';
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils';
import Shell from './Shell.vue';
import { createAppRouter } from './router';
import { getApiBasePath } from './api';
import { createMockEnvironment, MockAgentApi } from './testing/mock-agent-api';
import { githubWorkspace } from './github/workspace';
import { selectedRepository } from './github/repositories';
import { selectedNodeId } from './nodes';

let wrapper: VueWrapper | undefined;

afterEach(() => {
  wrapper?.unmount();
  wrapper = undefined;
  githubWorkspace.value = '';
  selectedRepository.value = '';
  for (const key of ['maatgen.showSystemMessages', 'maatgen.provider', 'maatgen.sidePanel', 'maatgen.sessionStatusFilter', 'maatgen.showAllServers']) {
    localStorage.removeItem(key);
  }
});

async function mountShell(initialPath = '/', api: MockAgentApi = new MockAgentApi()) {
  const router = createAppRouter();
  await router.push(initialPath);
  await router.isReady();
  const environment = createMockEnvironment(api);
  wrapper = mount(Shell, {
    global: { plugins: [router], provide: { agentApi: environment.agentApi, eventStreamFactory: environment.eventStreamFactory } },
  });
  await flushPromises();
  return { wrapper, router, api };
}

describe('Shell', () => {
  it('renders the existing Session view at "/"', async () => {
    const { wrapper } = await mountShell('/');
    expect(wrapper.find('.app-shell').exists()).toBe(true);
    expect(wrapper.find('a.shell-nav-link.active').text()).toBe('Session');
  });

  it('starts at All and filters sessions by repository and server independently of GitHub monitoring', async () => {
    const api = new MockAgentApi();
    const workspace = 'C:/demo/unmonitored & repo';
    const local = await api.createSession({ agent: 'codex', workspace });
    const other = await api.createSession({ agent: 'codex', workspace: 'C:/demo/other' });
    const remote = { ...local, id: 'remote', nodeId: 'remote-node', nodeName: 'Remote', firstPrompt: 'Remote session' };
    api.setAggregateSessions([
      { ...local, nodeId: 'local', nodeName: 'Local', firstPrompt: 'Local session' },
      { ...other, nodeId: 'local', nodeName: 'Local', firstPrompt: 'Other session' },
      remote,
    ]);
    const listNodes = api.listNodes.bind(api);
    vi.spyOn(api, 'listNodes').mockImplementation(async () => [
      ...await listNodes(),
      { id: 'remote-node', name: 'Remote', status: 'connected', createdAt: '' },
    ]);
    const { wrapper, router } = await mountShell('/', api);
    const repository = wrapper.get<HTMLSelectElement>('select.shell-repository');
    const sessions = () => wrapper.findAll('.session-item');
    expect(repository.element.selectedOptions[0]?.text).toBe('All');
    expect(sessions()).toHaveLength(3);

    const remoteOption = Array.from(repository.element.options).find((option) => option.text === `${workspace} · Remote`)!;
    await repository.setValue(remoteOption.value);
    await flushPromises();
    expect(sessions().map((item) => item.find('.session-title').text())).toEqual(['Remote session']);

    await repository.setValue('');
    await flushPromises();
    expect(sessions()).toHaveLength(3);

    await repository.setValue(remoteOption.value);
    await router.push({ name: 'github-issues' });
    await router.push({ name: 'sessions' });
    await flushPromises();
    expect(wrapper.get<HTMLSelectElement>('select.shell-repository').element.selectedOptions[0]?.text).toBe('All');
  });

  it('finds repository sessions beyond the first unfiltered page', async () => {
    localStorage.setItem('maatgen.showAllServers', '0');
    const api = new MockAgentApi();
    const workspace = 'C:/demo/outside-first-page';
    vi.useFakeTimers({ toFake: ['Date'] });
    try {
      vi.setSystemTime(new Date('2026-08-16T00:00:00Z'));
      await api.createSession({ agent: 'codex', workspace });
      vi.setSystemTime(new Date('2026-08-16T00:01:00Z'));
      for (let index = 0; index < 25; index++) {
        await api.createSession({ agent: 'codex', workspace: 'C:/demo/other' });
      }
    } finally {
      vi.useRealTimers();
    }
    const { wrapper } = await mountShell('/', api);
    const repository = wrapper.get<HTMLSelectElement>('select.shell-repository');
    const options = Array.from(repository.element.options);
    expect(wrapper.findAll('.session-item').every((item) => item.attributes('title') !== workspace)).toBe(true);
    await repository.setValue(options.find((option) => option.text === workspace)!.value);
    await flushPromises();
    expect(wrapper.findAll('.session-item').map((item) => item.attributes('title'))).toEqual([workspace]);
  });

  it('navigates to the GitHub Job view and highlights it', async () => {
    // RouterLink's click-interception is vue-router's own tested behavior;
    // pushing the route directly isolates what this test actually owns:
    // Shell's reactive nav highlighting and view swap in response to a
    // route change.
    const { wrapper, router } = await mountShell('/');
    await router.push({ name: 'github-events' });
    await flushPromises();
    expect(wrapper.text()).toContain('Job');
    expect(wrapper.find('a[href="/github/events"]').classes()).toContain('active');
  });

  it('renders the requested top menu order without a GitHub monitoring group', async () => {
    const { wrapper } = await mountShell('/');
    const labels = wrapper.findAll('.shell-nav > .shell-nav-link').map((link) => link.text());
    expect(labels).toEqual(['Session', 'Issue', 'PR', 'Job', '設定', 'モデル', 'サーバ']);
    expect(wrapper.find('.shell-nav-group').exists()).toBe(false);
    expect(wrapper.text()).not.toContain('GitHub監視');
  });

  it('always shows the server selector to the right of the repository selector', async () => {
    const { wrapper, router } = await mountShell('/');
    const navChildren = wrapper.find('.shell-nav').element.children;
    const repositoryIndex = Array.from(navChildren).findIndex((element) => element.classList.contains('shell-repository'));
    const serverIndex = Array.from(navChildren).findIndex((element) => element.classList.contains('node-selector'));
    expect(serverIndex).toBe(repositoryIndex + 1);
    expect(wrapper.find('.node-selector-toggle').text()).toContain('Local');

    await router.push({ name: 'server-settings' });
    await flushPromises();
    expect(wrapper.find('.node-selector-toggle').exists()).toBe(true);
  });

  it('updates the Run model picker after saving a provider model list', async () => {
    const { wrapper, router, api } = await mountShell('/models');
    expect(wrapper.get('a.shell-nav-link.active').text()).toBe('モデル');
    await wrapper.get('#provider-models-codex').setValue('model-added\n gpt-5.6-sol \nmodel-added');
    await wrapper.get('form.model-settings-card').trigger('submit');
    await flushPromises();

    expect(wrapper.get('#provider-models-codex').element).toHaveProperty('value', 'model-added\ngpt-5.6-sol');
    expect(wrapper.text()).toContain('保存しました');
    expect((await api.listProviders()).providers[1]?.models).toContain('claude-opus-5');

    await router.push({ name: 'sessions' });
    await flushPromises();
    expect(wrapper.findAll('select[aria-label="Model"] option').map((option) => option.text())).toContain('model-added');
  });

  it('adds a newly saved Node Name to the server selector and allows selecting it', async () => {
    const { wrapper, api } = await mountShell('/server');
    const textInputs = wrapper.findAll('input[type="text"]');
    await textInputs[0]!.setValue('upper-host');
    await textInputs[1]!.setValue('3101');
    await textInputs[2]!.setValue('linux-dev');
    await textInputs[3]!.setValue('Linux dev box');
    const addButton = wrapper.findAll('.github-form-actions button').find((button) => button.text() === '追加')!;
    await addButton.trigger('click');
    await flushPromises();

    const [upstream] = await api.listUpstreams();
    const nodeId = `upstream:${upstream!.config.id}`;

    await wrapper.get('.node-selector-toggle').trigger('click');
    const option = wrapper.findAll('.node-option').find((candidate) => candidate.text().includes('Linux dev box'))!;
    expect(option.exists()).toBe(true);
    await option.trigger('click');
    expect(wrapper.get('.node-selector-toggle').text()).toContain('Linux dev box');
    expect(selectedNodeId.value).toBe(nodeId);
    expect(getApiBasePath()).toBe(`/api/upstreams/${upstream!.config.id}`);
    expect(new URLSearchParams(window.location.search).get('node')).toBe(nodeId);

    const issueLink = wrapper.findAll('.shell-nav-link').find((link) => link.text() === 'Issue');
    const issueHref = issueLink?.attributes('href');
    expect(issueHref).toBeDefined();
    expect(new URL(issueHref!, window.location.origin).searchParams.get('node')).toBe(nodeId);
  });

  it('redirects "/github" to the event history route', async () => {
    const { router } = await mountShell('/github');
    expect(router.currentRoute.value.name).toBe('github-events');
  });

  it('shows a neutral placeholder when no repository is registered yet', async () => {
    const api = new MockAgentApi();
    await api.deleteGitHubMonitor('C:/demo/current-repository');
    const { wrapper } = await mountShell('/github/issues', api);
    expect(wrapper.find('.shell-repository').text()).toBe('リポジトリ未登録');
  });

  it('lists every registered repository, grouping by remote, and defaults to the first one', async () => {
    const { wrapper } = await mountShell('/github/issues');
    // The option text stays short (owner/name only, host dropped) so the
    // nav bar's other buttons never wrap; the full host/owner/name identity
    // is still the option's value and the select's title.
    const options = wrapper.findAll('select.shell-repository option').map((option) => option.text());
    expect(options).toEqual(['octo-demo/example-repo']);
    const select = wrapper.find('select.shell-repository').element as HTMLSelectElement;
    expect(select.value).toBe('github.com/octo-demo/example-repo');
    expect(select.title).toBe('github.com/octo-demo/example-repo');
  });

  it('resolves and displays the GitHub repository once a Session workspace is set (as App.vue does on select)', async () => {
    const api = new MockAgentApi();
    await api.createGitHubMonitor({ workspace: 'C:/demo/other-repository', pollIntervalSeconds: 300 });
    const { wrapper } = await mountShell('/github/issues', api);
    githubWorkspace.value = 'C:/demo/current-repository';
    await flushPromises();
    const select = wrapper.find('select.shell-repository.resolved').element as HTMLSelectElement;
    expect(select.value).toBe('github.com/octo-demo/example-repo');
  });

  it('registers a new Repository path as a monitored repository when the ＋ button creates a Session', async () => {
    const api = new MockAgentApi();
    const { wrapper } = await mountShell('/', api);
    await wrapper.find('#workspace').setValue('C:/demo/new-repository');
    await wrapper.find('form.new-session').trigger('submit');
    await flushPromises();
    const monitors = await api.listGitHubMonitors();
    expect(monitors.filter((monitor) => monitor.repository === 'C:/demo/new-repository')).toHaveLength(1);
  });

  it('does not register a repository a second time when it is already monitored', async () => {
    const api = new MockAgentApi();
    await api.createGitHubMonitor({ workspace: 'C:/demo/current-repository', pollIntervalSeconds: 300 });
    const { wrapper } = await mountShell('/', api);
    await wrapper.find('#workspace').setValue('C:/demo/current-repository');
    await wrapper.find('form.new-session').trigger('submit');
    await flushPromises();
    const monitors = await api.listGitHubMonitors();
    expect(monitors.filter((monitor) => monitor.repository === 'C:/demo/current-repository')).toHaveLength(1);
  });
});
