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
    if (path === '/api/models') {
      return { data: [{ id: 'core' }, { id: 'hemat' }, { id: 'ds' }, { id: 'gpt-4o' }, { id: 'claude-x' }] };
    }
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
    // Scoped key stores 5 entries; the table shows the first 3 plus a +N chip.
    expect(screen.getByText('core')).not.toBeNull();
    expect(screen.getByText('+2')).not.toBeNull();
  });

  it('PATCHes only the allowlist, never the secret, and reports the count', async () => {
    await renderPage();
    await fireEvent.click(screen.getByRole('button', { name: /Edit model access for Production API/i }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).toContain('All models permitted');

    const input = screen.getByLabelText('Add model to allowlist');
    await fireEvent.input(input, { target: { value: 'core' } });
    await fireEvent.keyDown(input, { key: 'Enter' });
    await fireEvent.input(input, { target: { value: 'gpt-4*' } });
    await fireEvent.keyDown(input, { key: 'Enter' });

    await fireEvent.click(screen.getByRole('button', { name: /Save access/i }));

    await waitFor(() => expect(mocks.patch).toHaveBeenCalledTimes(1));
    const [path, body] = mocks.patch.mock.calls[0] as unknown as [string, any];
    expect(path).toBe('/api/keys/k-open');
    expect(body).toEqual({ allowed_models: ['core', 'gpt-4*'] });
    expect(Object.keys(body)).toEqual(['allowed_models']);
    // Reloaded so the table reflects the saved policy.
    expect(mocks.get.mock.calls.some(c => c[0] === '/api/keys')).toBe(true);
  });

  it('clearing every chip sends an empty list, which means "all models"', async () => {
    await renderPage();
    await fireEvent.click(screen.getByRole('button', { name: /Edit model access for Team A/i }));
    const dialog = await screen.findByRole('dialog');

    // Remove all five stored entries via their aria-labels.
    for (const model of ['core', 'hemat', 'ds', 'kiro', 'gpt-4*']) {
      await fireEvent.click(screen.getByLabelText(`Remove ${model}`));
    }
    expect(dialog.textContent).toContain('All models permitted');

    await fireEvent.click(screen.getByRole('button', { name: /Save access/i }));
    await waitFor(() => expect(mocks.patch).toHaveBeenCalledTimes(1));
    const [, body] = mocks.patch.mock.calls[0] as unknown as [string, any];
    expect(body).toEqual({ allowed_models: [] });
  });

  it('creates a key with the allowlist chosen in the create form', async () => {
    await renderPage();
    await fireEvent.click(screen.getByRole('button', { name: /^Create Key$/i }));

    const nameInput = screen.getByLabelText('Key name');
    await fireEvent.input(nameInput, { target: { value: 'CI' } });

    const modelInput = screen.getAllByLabelText('Add model to allowlist')[0];
    await fireEvent.input(modelInput, { target: { value: 'core' } });
    await fireEvent.keyDown(modelInput, { key: 'Enter' });

    await fireEvent.click(screen.getByRole('button', { name: /^Create key$/i }));
    await waitFor(() => expect(mocks.post).toHaveBeenCalledTimes(1));
    const [path, body] = mocks.post.mock.calls[0] as unknown as [string, any];
    expect(path).toBe('/api/keys');
    expect(body).toMatchObject({ action: 'create', name: 'CI', allowed_models: ['core'] });
  });
});
