import { afterEach, describe, expect, it, vi } from 'vitest';
import { AgentManagerClient, AgentManagerError } from './agent-manager-client.js';

afterEach(() => vi.unstubAllGlobals());

describe('AgentManagerClient session integration', () => {
  it('loads the provider and model catalog', async () => {
    const fetch = vi.fn().mockResolvedValue(new Response(JSON.stringify({
      providers: [{ id: 'codex', label: 'Codex', models: ['gpt-5.6-sol'], defaultModel: 'gpt-5.6-sol' }],
    }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);

    await expect(new AgentManagerClient('http://127.0.0.1:3100').listProviders()).resolves.toEqual([
      { id: 'codex', label: 'Codex', models: ['gpt-5.6-sol'], defaultModel: 'gpt-5.6-sol' },
    ]);
    expect(fetch).toHaveBeenCalledWith('http://127.0.0.1:3100/api/v1/providers', expect.any(Object));
  });

  it('loads all configured providers and saves the ordered model list', async () => {
    const provider = { id: 'copilot', label: 'GitHub Copilot', models: ['model-added', 'auto'], defaultModel: 'auto' };
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({ providers: [provider] })))
      .mockResolvedValueOnce(new Response(JSON.stringify(provider)));
    vi.stubGlobal('fetch', fetch);
    const client = new AgentManagerClient('http://127.0.0.1:3100');

    await expect(client.listProviders(true)).resolves.toEqual([provider]);
    await expect(client.setProviderModels('copilot', provider.models)).resolves.toEqual(provider);
    expect(fetch).toHaveBeenNthCalledWith(1, 'http://127.0.0.1:3100/api/v1/providers?includeUnavailable=true', expect.any(Object));
    expect(fetch).toHaveBeenNthCalledWith(2, 'http://127.0.0.1:3100/api/v1/providers/copilot/models', expect.objectContaining({
      method: 'PUT',
      body: JSON.stringify({ models: provider.models }),
    }));
  });

  it('reads every shared Manager session page used by the Web app', async () => {
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({
        sessions: [{ id: 'vscode-session', agent: 'codex', workspace: 'C:/repo', workspaceKind: 'git_repository', status: 'closed', createdAt: '2026-08-15T00:00:00Z' }],
        nextCursor: 'next',
      }), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify({
        sessions: [{ id: 'older-session', agent: 'codex', workspace: 'C:/repo', workspaceKind: 'git_repository', status: 'closed', createdAt: '2026-08-14T00:00:00Z' }],
      }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);

    const sessions = await new AgentManagerClient('http://127.0.0.1:3100').listSessions();

    expect(sessions.map((session) => session.id)).toEqual(['vscode-session', 'older-session']);
    expect(fetch).toHaveBeenNthCalledWith(1, 'http://127.0.0.1:3100/api/v1/sessions?limit=100&status=all', expect.any(Object));
    expect(String(fetch.mock.calls[1]?.[0])).toContain('cursor=next');
  });

  it('loads and decides pending command approvals', async () => {
    const approval = { id: 'approval-1', command: 'go test ./...', status: 'pending', factors: [], segments: [] };
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({ approvals: [approval] }), { status: 200 }))
      .mockResolvedValueOnce(new Response(JSON.stringify({ ...approval, status: 'approved' }), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    const client = new AgentManagerClient('http://127.0.0.1:3100');

    await expect(client.listApprovals('session-1')).resolves.toEqual([approval]);
    await client.decideApproval('session-1', 'approval-1', { decision: 'allow_session', ruleArgv: ['go', 'test', '*'] });

    expect(fetch).toHaveBeenNthCalledWith(1, 'http://127.0.0.1:3100/api/v1/sessions/session-1/approvals?status=pending', expect.any(Object));
    expect(fetch).toHaveBeenNthCalledWith(2, 'http://127.0.0.1:3100/api/v1/sessions/session-1/approvals/approval-1/decision', expect.objectContaining({
      method: 'POST', body: JSON.stringify({ decision: 'allow_session', ruleArgv: ['go', 'test', '*'] }),
    }));
  });

  it('restores hunk, file, and Run changes through checkpoint endpoints', async () => {
    const changeSet = { sessionId: 'session-1', checkpointId: 'checkpoint-1', files: [] };
    const fetch = vi.fn().mockImplementation(async () => new Response(JSON.stringify(changeSet), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    const client = new AgentManagerClient('http://127.0.0.1:3100');

    await client.restoreHunk('session-1', 'checkpoint-1', 'hunk-1');
    await client.restoreFile('session-1', 'checkpoint-1', 'file-1');
    await client.restoreAllChanges('session-1', 'checkpoint-1');

    expect(fetch).toHaveBeenNthCalledWith(1, 'http://127.0.0.1:3100/api/v1/sessions/session-1/checkpoints/checkpoint-1/hunks/hunk-1/restore', expect.objectContaining({ method: 'POST' }));
    expect(fetch).toHaveBeenNthCalledWith(2, 'http://127.0.0.1:3100/api/v1/sessions/session-1/checkpoints/checkpoint-1/files/file-1/restore', expect.objectContaining({ method: 'POST' }));
    expect(fetch).toHaveBeenNthCalledWith(3, 'http://127.0.0.1:3100/api/v1/sessions/session-1/checkpoints/checkpoint-1/restore', expect.objectContaining({ method: 'POST' }));
  });

  it('reads Git status and sends commit and push actions through the Manager', async () => {
    const status = { sessionId: 'session-1', branch: 'main', ahead: 1, behind: 0, files: [] };
    const fetch = vi.fn().mockImplementation(async () => new Response(JSON.stringify(status), { status: 200 }));
    vi.stubGlobal('fetch', fetch);
    const client = new AgentManagerClient('http://127.0.0.1:3100');

    await client.getGitStatus('session-1');
    await client.commitGitChanges('session-1', 'ship it');
    await client.pushGitChanges('session-1');

    expect(fetch).toHaveBeenNthCalledWith(1, 'http://127.0.0.1:3100/api/v1/sessions/session-1/git', expect.any(Object));
    expect(fetch).toHaveBeenNthCalledWith(2, 'http://127.0.0.1:3100/api/v1/sessions/session-1/git/commit', expect.objectContaining({ method: 'POST', body: JSON.stringify({ message: 'ship it' }) }));
    expect(fetch).toHaveBeenNthCalledWith(3, 'http://127.0.0.1:3100/api/v1/sessions/session-1/git/push', expect.objectContaining({ method: 'POST' }));
  });

  it('retains the Manager error code for restore conflicts', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(JSON.stringify({
      error: { code: 'checkpoint_conflict', message: 'current content changed' },
    }), { status: 409 })));

    const error = await new AgentManagerClient('http://127.0.0.1:3100')
      .restoreFile('session-1', 'checkpoint-1', 'file-1')
      .catch((cause: unknown) => cause);

    expect(error).toBeInstanceOf(AgentManagerError);
    expect(error).toMatchObject({ status: 409, code: 'checkpoint_conflict', message: 'current content changed' });
  });
});
