import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import KeysPage from '../src/routes/dashboard/keys/+page.svelte';

const mocks = vi.hoisted(() => ({
  get: vi.fn(async (path: string) => {
    if (path === '/api/keys') {
      return {
        data: [
          { id: 'k-open', name: 'Production API', prefix: 'sk-l…0bd3', created_at: '2026-12-01T00:00:00Z' },
          {
            id: 'k-scoped',
            name: 'Team A',
            prefix: 'sk-l…9fff',
            created_at: '2026-12-02T00:00:00Z',
            allowed_models: ['core', 'hemat', 'ds', 'kiro', 'gpt-4*'],
          },
        ],
      };
    }
    if (path === '/api/models/discovered') {
      return {
        data: [
          { model_id: 'core', connection_name: 'cc-alpha', owned_by: 'commandcode' },
          { model_id: 'core', connection_name: 'cc-backup', owned_by: 'commandcode' },
          { model_id: 'hemat', connection_name: '9r', owned_by: 'router' },
          { model_id: 'ds', connection_name: '9r', owned_by: 'router' },
          { model_id: 'kiro', connection_name: '9r', owned_by: 'router' },
          { model_id: 'gpt-4o', connection_name: 'openai', owned_by: 'openai' },
        ],
      };
    }
    if (path === '/api/aliases') return { data: { fast: 'core' } };
    if (path === '/api/combos') return { data: [{ name: 'cepat' }, { name: 'coding' }] };
    return { data: [] };
  }),
  post: vi.fn(async () => ({ id: 'k-new', name: 'CI', key: 'sk-lintasan-secret', prefix: 'sk-l…cret' })),
  patch: vi.fn(async () => ({ status: 'updated' })),
  del: vi.fn(async () => ({ status: 'deleted' })),
}));

vi.mock('$lib/api', () => ({
  api: { get: mocks.get, post: mocks.post, patch: mocks.patch, delete: mocks.del },
}));
vi.mock('$lib/toast', () => ({ showToast: vi.fn() }));
vi.mock('$lib/confirm', () => ({ confirmAction: vi.fn(async () => true) }));

async function renderPage() {
  render(KeysPage);
  await screen.findByText('Production API');
}

async function openEditor(name: RegExp) {
  await fireEvent.click(screen.getByRole('button', { name }));
  const dialog = await screen.findByRole('dialog');
  // picker opens on demand; wait for the discovered catalogue to populate
  const trigger = screen.getByRole('button', { name: /Pick from|Add model or route|Loading model list/i });
  await fireEvent.click(trigger);
  await screen.findByRole('listbox', { name: 'Available models' });
  return dialog;
}

describe('API keys model access', () => {
  beforeEach(() => {
    mocks.get.mockClear();
    mocks.post.mockClear();
    mocks.patch.mockClear();
    mocks.del.mockClear();
  });
  afterEach(cleanup);

  it('shows "All models" for an unrestricted key and chips for a scoped one', async () => {
    await renderPage();
    expect(screen.getByText('All models')).not.toBeNull();
    expect(screen.getByText('core')).not.toBeNull();
    expect(screen.getByText('+2')).not.toBeNull();
  });

  it('browses the gateway catalogue instead of requiring a typed id', async () => {
    await renderPage();
    await openEditor(/Edit model access for Production API/i);

    // Deduped catalogue: `core` appears once even though two connections serve it,
    // and aliases are offered as routes.
    const options = screen.getAllByRole('option');
    const ids = options.map(o => o.textContent?.trim().split('\n')[0] ?? '');
    expect(ids.filter(id => id.startsWith('core'))).toHaveLength(1);
    expect(ids.some(id => id.includes('fast'))).toBe(true);
    expect(ids.some(id => id.includes('cepat'))).toBe(true);
    expect(ids.some(id => id.includes('coding'))).toBe(true);
    // The panel reports how many models are selectable, so "not in our gateway" is visible.
    expect(screen.getByText(/Pick from \d+ models and routes/)).not.toBeNull();
  });

  it('filters the catalogue as you type and adds the clicked model', async () => {
    await renderPage();
    await openEditor(/Edit model access for Production API/i);

    const search = screen.getByRole('combobox');
    await fireEvent.input(search, { target: { value: 'gpt' } });
    const visible = screen.getAllByRole('option');
    expect(visible).toHaveLength(1);
    expect(visible[0].textContent).toContain('gpt-4o');

    await fireEvent.click(visible[0]);
    await fireEvent.click(screen.getByRole('button', { name: /Save access/i }));

    await waitFor(() => expect(mocks.patch).toHaveBeenCalledTimes(1));
    const [path, body] = mocks.patch.mock.calls[0] as unknown as [string, any];
    expect(path).toBe('/api/keys/k-open');
    expect(body).toEqual({ allowed_models: ['gpt-4o'] });
    expect(Object.keys(body)).toEqual(['allowed_models']);
  });

  it('warns when a stored id is not served by this gateway', async () => {
    await renderPage();
    // k-scoped stores `gpt-4*` (a pattern, fine) — craft an unmatched one instead.
    await fireEvent.click(screen.getByRole('button', { name: /Edit model access for Team A/i }));
    await screen.findByRole('dialog');

    // Type an id the catalogue does not contain and add it anyway.
    const trigger = screen.getByRole('button', { name: /Pick from|Add model or route|Loading model list/i });
    await fireEvent.click(trigger);
    await screen.findByRole('listbox', { name: 'Available models' });
    const box = screen.getByRole('combobox');
    await fireEvent.input(box, { target: { value: 'cor' } });
    await fireEvent.click(screen.getByRole('button', { name: /Add “cor” anyway/i }));

    await waitFor(() => expect(screen.getByText(/Not found in this gateway/i)).not.toBeNull());
    expect(screen.getByText(/no connection serves this id/i)).not.toBeNull();
  });

  it('clearing every chip sends an empty list, which means "all models"', async () => {
    await renderPage();
    await fireEvent.click(screen.getByRole('button', { name: /Edit model access for Team A/i }));
    await screen.findByRole('dialog');

    for (const model of ['core', 'hemat', 'ds', 'kiro', 'gpt-4*']) {
      await fireEvent.click(screen.getByLabelText(`Remove ${model}`));
    }
    expect(screen.getByText(/No restriction/i)).not.toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: /Save access/i }));
    await waitFor(() => expect(mocks.patch).toHaveBeenCalledTimes(1));
    const [, body] = mocks.patch.mock.calls[0] as unknown as [string, any];
    expect(body).toEqual({ allowed_models: [] });
  });

  it('creates a key with the allowlist chosen in the create form', async () => {
    await renderPage();
    await fireEvent.click(screen.getByRole('button', { name: /^Create Key$/i }));

    await fireEvent.input(screen.getByLabelText('Key name'), { target: { value: 'CI' } });

    const trigger = await screen.findByRole('button', { name: /Pick from|Add model or route|Loading model list/i });
    await fireEvent.click(trigger);
    await screen.findByRole('listbox', { name: 'Available models' });
    const search = screen.getByRole('combobox');
    await fireEvent.input(search, { target: { value: 'core' } });
    await fireEvent.click(screen.getAllByRole('option')[0]);

    await fireEvent.click(screen.getByRole('button', { name: /^Create key$/i }));
    await waitFor(() => expect(mocks.post).toHaveBeenCalledTimes(1));
    const [path, body] = mocks.post.mock.calls[0] as unknown as [string, any];
    expect(path).toBe('/api/keys');
    expect(body).toMatchObject({ action: 'create', name: 'CI', allowed_models: ['core'] });
  });
});
