import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import ModelsPage from '../src/routes/dashboard/models/+page.svelte';
import {
  DEFAULT_RANK_WEIGHTS, allSelectableIDs, badgeFor, describeEffective, describeSave, parseRankWeights,
  selectableModels, selectionOf, smartnessSource, summarizeDrift, toggleSelection, topSmartModels,
  weightsPayload, type ModelPrefsModel, type ModelPrefsResponse,
} from '../src/lib/model-selection';

// ─────────────────────────────────────────────────────────────────────────────
// Task 7 — the model-selection panel's DECISIONS, tested without a browser.
//
// The panel is allowed to be pretty; what it must never be is misleading. Each
// block below pins one claim the UI makes to an operator:
//
//   badge      "dead" means upstream rejected this model, "cold" means nobody
//              has ever called it, and those must never swap.
//   drift      a selection that no longer matches upstream must be visible, and
//              "new model" must stay silent until the user has chosen anything.
//   buttons    "Top-3 smartest" must never select an inactive model (a stored
//              preference that resolves to nothing is a blackhole), and
//              "Clear" must mean EVERYTHING.
//   weights    a malformed setting must fall back to the shipped defaults, not
//              to zeros, or the sliders would silently lie.
// ─────────────────────────────────────────────────────────────────────────────

function model(overrides: Partial<ModelPrefsModel> = {}): ModelPrefsModel {
  return {
    model_id: 'gpt-6.2-sol',
    is_active: true,
    enabled: false,
    explicit: false,
    context_window: 128000,
    price_factor: 1,
    health: { alive: true, success_rate: 1, attempts: 5 },
    rank: 1,
    score: 0.8,
    rank_boost: 0,
    ...overrides,
  };
}

describe('badgeFor', () => {
  it('reports a proven model as alive with its success rate', () => {
    const badge = badgeFor(model({ health: { alive: true, success_rate: 0.94, attempts: 17, latency_ms: 412 } }));
    expect(badge.kind).toBe('alive');
    expect(badge.label).toBe('alive 94%');
    expect(badge.title).toContain('17 attempts');
    expect(badge.title).toContain('412 ms');
  });

  it('reports a model with no history as cold, never as alive', () => {
    const badge = badgeFor(model({ health: { alive: true, success_rate: 0.8, attempts: 0 } }));
    expect(badge.kind).toBe('cold');
    expect(badge.label).toBe('cold');
    // The whole point: the 0.8 cold-start rate is an assumption, and the title
    // must say so rather than presenting it as measured.
    expect(badge.title).toContain('assumption');
  });

  it('includes the upstream error code when a model is dead', () => {
    const badge = badgeFor(model({ health: { alive: false, success_rate: 0, attempts: 6, last_error_code: 'model_not_found' } }));
    expect(badge.kind).toBe('dead');
    expect(badge.label).toBe('dead (model_not_found)');
    expect(badge.title).toContain('model_not_found');
  });

  it('reports dead without a code when the failure was observed, not explicit', () => {
    const badge = badgeFor(model({ health: { alive: false, success_rate: 0.05, attempts: 20 } }));
    expect(badge.kind).toBe('dead');
    expect(badge.label).toBe('dead');
    expect(badge.title).toContain('5%');
  });

  it('treats an inactive model as unusable regardless of its history', () => {
    const badge = badgeFor(model({ is_active: false, health: { alive: true, success_rate: 1, attempts: 9 } }));
    expect(badge.kind).toBe('dead');
    expect(badge.label).toBe('inactive');
  });
});

describe('summarizeDrift', () => {
  it('is silent when everything matches', () => {
    const d = summarizeDrift({ missing: [], new: [] }, true);
    expect(d.hasMissing).toBe(false);
    expect(d.hasNew).toBe(false);
  });

  it('counts retired selections and names them', () => {
    const d = summarizeDrift({ missing: ['glm-5.4'], new: [] }, true);
    expect(d.hasMissing).toBe(true);
    expect(d.missingLabel).toBe('1 selected model is gone from upstream');
    expect(d.missingDetail).toBe('glm-5.4');
  });

  it('pluralises correctly for several retired selections', () => {
    const d = summarizeDrift({ missing: ['glm-5.4', 'a', 'b'], new: [] }, true);
    expect(d.missingLabel).toBe('3 selected models are gone from upstream');
    expect(d.missingDetail).toBe('glm-5.4, a, b');
  });

  it('suppresses "new" until the user has actually chosen something', () => {
    // This is the trap: with no preference rows every active model is already in
    // effect, so "2 new models" would be false and would train people to ignore
    // the strip.
    expect(summarizeDrift({ missing: [], new: ['x', 'y'] }, false).hasNew).toBe(false);
    expect(summarizeDrift({ missing: [], new: ['x', 'y'] }, true).hasNew).toBe(true);
    expect(summarizeDrift({ missing: [], new: ['x', 'y'] }, true).newLabel).toBe('2 new models have not been selected yet');
  });

  it('survives a response with no drift field at all', () => {
    const d = summarizeDrift(undefined, true);
    expect(d).toMatchObject({ missingCount: 0, newCount: 0, hasMissing: false, hasNew: false });
  });
});

describe('selection helpers', () => {
  const models = [
    model({ model_id: 'gpt-6.2-sol', rank: 1 }),
    model({ model_id: 'glm-5.4', rank: 0.5 }),
    model({ model_id: 'deepseek-4.1-flash-1m', rank: 0 }),
    model({ model_id: 'retired-model', rank: 0.9, is_active: false }),
  ];

  it('splits selectable from inactive without dropping either', () => {
    const split = selectableModels(models);
    expect(split.selectable.map(m => m.model_id)).toEqual(['gpt-6.2-sol', 'glm-5.4', 'deepseek-4.1-flash-1m']);
    expect(split.disabled.map(m => m.model_id)).toEqual(['retired-model']);
  });

  it('never selects an inactive model for top-3', () => {
    const ids = topSmartModels(models, 3);
    expect(ids).toEqual(['gpt-6.2-sol', 'glm-5.4', 'deepseek-4.1-flash-1m']);
    expect(ids).not.toContain('retired-model');
  });

  it('returns fewer than N when fewer are active', () => {
    expect(topSmartModels(models, 10)).toHaveLength(3);
    expect(topSmartModels(models, 0)).toEqual([]);
  });

  it('selects every active model for "Select all"', () => {
    expect(allSelectableIDs(models)).toEqual(['gpt-6.2-sol', 'glm-5.4', 'deepseek-4.1-flash-1m']);
  });

  it('toggles by replacing the set so state binding observes the change', () => {
    const before = new Set(['a']);
    const added = toggleSelection(before, 'b');
    const removed = toggleSelection(added, 'a');
    expect(added).not.toBe(before);
    expect(before.has('b')).toBe(false); // original untouched
    expect([...added]).toEqual(['a', 'b']);
    expect([...removed]).toEqual(['b']);
  });

  it('reads the effective selection from the response', () => {
    const resp: ModelPrefsResponse = {
      models: [
        model({ model_id: 'a', enabled: true, explicit: true }),
        model({ model_id: 'b', enabled: false }),
        model({ model_id: 'retired', enabled: false, is_active: false }),
      ],
      drift: { missing: [], new: [] },
      has_prefs: true,
    };
    expect(selectionOf(resp)).toEqual(['a']);
  });
});

describe('save wording', () => {
  it('explains that an empty selection means everything, not nothing', () => {
    const outcome = describeSave(new Set());
    expect(outcome.sentEmpty).toBe(true);
    expect(outcome.message).toContain('every active model');
  });

  it('names the exact count for a non-empty selection', () => {
    expect(describeSave(new Set(['a'])).message).toBe('Auto-routing will use exactly this 1 model.');
    expect(describeSave(new Set(['a', 'b', 'c'])).message).toBe('Auto-routing will use exactly these 3 models.');
  });

  it('summarises the effective selection for the header line', () => {
    const resp: ModelPrefsResponse = {
      models: [model({ model_id: 'a', enabled: true }), model({ model_id: 'b' }), model({ model_id: 'c', is_active: false })],
      drift: { missing: [], new: [] },
      has_prefs: false,
    };
    expect(describeEffective(resp, new Set())).toBe('All 2 active models enabled');
    expect(describeEffective(resp, new Set(['a']))).toBe('1 of 2 active models enabled');
    expect(describeEffective(undefined, new Set())).toBe('');
  });

  it('surfaces where the rank score came from', () => {
    expect(smartnessSource(model())).toBe('name');
    expect(smartnessSource(model({ quality_override: 0.93 }))).toBe('override');
    // 0 is a legitimate (terrible) override and must not be confused with unset.
    expect(smartnessSource(model({ quality_override: 0 }))).toBe('override');
  });
});

describe('rank weights', () => {
  it('parses the stored JSON string', () => {
    const parsed = parseRankWeights('{"smartness":0.9,"health":0.1,"latency":0.2,"context":0.3,"cost":0.4,"uncensored_penalty":0.05}');
    expect(parsed).toEqual({ smartness: 0.9, health: 0.1, latency: 0.2, context: 0.3, cost: 0.4, uncensored_penalty: 0.05 });
  });

  it('falls back to defaults when the setting is absent', () => {
    expect(parseRankWeights(undefined)).toEqual(DEFAULT_RANK_WEIGHTS);
    expect(parseRankWeights('')).toEqual(DEFAULT_RANK_WEIGHTS);
    expect(parseRankWeights(null)).toEqual(DEFAULT_RANK_WEIGHTS);
  });

  it('falls back to defaults on malformed JSON instead of to zeros', () => {
    // Zeroed weights would make every slider silently arbitrary.
    expect(parseRankWeights('{not json')).toEqual(DEFAULT_RANK_WEIGHTS);
    expect(parseRankWeights('"a string"')).toEqual(DEFAULT_RANK_WEIGHTS);
    expect(parseRankWeights('[1,2,3]')).toEqual(DEFAULT_RANK_WEIGHTS);
  });

  it('keeps defaults for individual axes a stored object omits', () => {
    const parsed = parseRankWeights('{"smartness":0.75}');
    expect(parsed.smartness).toBe(0.75);
    expect(parsed.health).toBe(DEFAULT_RANK_WEIGHTS.health);
  });

  it('ignores negative or non-numeric axis values', () => {
    const parsed = parseRankWeights('{"smartness":-1,"health":"lots","latency":0.42}');
    expect(parsed.smartness).toBe(DEFAULT_RANK_WEIGHTS.smartness);
    expect(parsed.health).toBe(DEFAULT_RANK_WEIGHTS.health);
    expect(parsed.latency).toBe(0.42);
  });

  it('serialises back into the shape the backend unmarshals', () => {
    const payload = weightsPayload(DEFAULT_RANK_WEIGHTS);
    expect(Object.keys(payload)).toEqual(['auto_rank_weights']);
    expect(JSON.parse(payload.auto_rank_weights)).toEqual(DEFAULT_RANK_WEIGHTS);
  });
});

// ─── Panel behaviour over mocked API responses ──────────────────────────────
//
// These drive the real component: open a provider panel, click the shortcut
// buttons, save, and assert the request body the backend would receive. The
// request body is the contract — a wrong body silently empties a provider.

const mocks = vi.hoisted(() => ({
  models: [] as any[],
  connections: [] as any[],
  prefs: {} as Record<string, any>,
  get: vi.fn(async (path: string) => {
    if (path === '/v1/models') return { data: mocks.models };
    if (path === '/api/connections') return { data: mocks.connections };
    if (path === '/api/aliases') return { data: {} };
    if (path === '/api/settings') return { data: {} };
    const match = path.match(/^\/api\/connections\/([^/]+)\/model-prefs$/);
    if (match) {
      const connID = decodeURIComponent(match[1]);
      const data = mocks.prefs[connID];
      if (!data) throw new Error('model-prefs unavailable');
      return data;
    }
    return { data: [] };
  }),
  post: vi.fn(),
  put: vi.fn(async () => ({ ok: true, enabled: 1, explicit: true })),
  showToast: vi.fn(),
}));

vi.mock('$lib/api', () => ({ api: { get: mocks.get, post: mocks.post, put: mocks.put } }));
vi.mock('$lib/toast', () => ({ showToast: mocks.showToast }));

function prefsResponse(): any {
  return {
    models: [
      { model_id: 'gpt-6.2-sol', is_active: true, enabled: true, explicit: true, context_window: 128000, price_factor: 2,
        health: { alive: true, success_rate: 1, attempts: 4 }, rank: 1, score: 0.91, rank_boost: 0 },
      { model_id: 'glm-5.4', is_active: true, enabled: false, explicit: false, context_window: 64000, price_factor: 1,
        health: { alive: true, success_rate: 0.8, attempts: 0 }, rank: 0.5, score: 0.7, rank_boost: 0 },
      { model_id: 'deepseek-4.1-flash-1m', is_active: true, enabled: false, explicit: false, context_window: 1000000, price_factor: 0,
        health: { alive: false, success_rate: 0, attempts: 9, last_error_code: 'model_not_found' }, rank: 0, score: -0.4, rank_boost: 0 },
    ],
    drift: { missing: ['glm-4.9-old'], new: ['glm-5.4'] },
    has_prefs: true,
  };
}

async function openFirstPanel() {
  render(ModelsPage);
  const toggle = await screen.findByRole('button', { name: /Demo Account/ });
  await fireEvent.click(toggle);
  await screen.findByRole('button', { name: 'Save selection' });
}

describe('Model selection panel', () => {
  afterEach(() => cleanup());

  it('renders both drift strips with the real counts', async () => {
    mocks.models = [
      { id: 'gpt-6.2-sol', connection_id: 'conn-1', owned_by: 'Demo' },
      { id: 'glm-5.4', connection_id: 'conn-1', owned_by: 'Demo' },
    ];
    mocks.connections = [{ id: 'conn-1', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = { 'conn-1': prefsResponse() };
    await openFirstPanel();

    expect(await screen.findByText('1 selected model is gone from upstream')).not.toBeNull();
    expect(screen.getByText(/glm-4.9-old/)).not.toBeNull();
    expect(screen.getByText('1 new model has not been selected yet')).not.toBeNull();
  });

  it('renders a cold badge for a model with no attempts and dead for a 404', async () => {
    mocks.models = [{ id: 'glm-5.4', connection_id: 'conn-1', owned_by: 'Demo' }];
    mocks.connections = [{ id: 'conn-1', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = { 'conn-1': prefsResponse() };
    await openFirstPanel();

    expect(screen.getByText('cold')).not.toBeNull();
    expect(screen.getByText('dead (model_not_found)')).not.toBeNull();
    expect(screen.getByText('alive 100%')).not.toBeNull();
  });

  it('sends exactly the top-3 smartest model ids', async () => {
    mocks.models = [{ id: 'gpt-6.2-sol', connection_id: 'conn-1', owned_by: 'Demo' }];
    mocks.connections = [{ id: 'conn-1', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = { 'conn-1': prefsResponse() };
    await openFirstPanel();

    await fireEvent.click(screen.getByRole('button', { name: /Top-3 smartest/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save selection' }));

    await waitFor(() => expect(mocks.put).toHaveBeenCalledWith(
      '/api/connections/conn-1/model-prefs',
      { enabled: ['gpt-6.2-sol', 'glm-5.4', 'deepseek-4.1-flash-1m'] },
    ));
  });

  it('sends an empty array for "Clear (= all)" and says it restored the provider', async () => {
    mocks.models = [{ id: 'gpt-6.2-sol', connection_id: 'conn-1', owned_by: 'Demo' }];
    mocks.connections = [{ id: 'conn-1', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = { 'conn-1': prefsResponse() };
    mocks.put.mockResolvedValueOnce({ ok: true, enabled: 3, explicit: false });
    await openFirstPanel();

    await fireEvent.click(screen.getByRole('button', { name: /Clear \(= all\)/ }));
    // The label must explain the consequence BEFORE the save. Scoped to the
    // summary hint ("for auto-routing") because the panel's static description
    // also mentions "every active model stays eligible".
    expect(screen.getByText(/Empty selection = every active model stays eligible for auto-routing/)).not.toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Save selection' }));

    await waitFor(() => expect(mocks.put).toHaveBeenCalledWith('/api/connections/conn-1/model-prefs', { enabled: [] }));
    await waitFor(() => expect(mocks.showToast).toHaveBeenCalledWith(
      'Selection cleared — all 3 active models stay eligible', 'success', 2600,
    ));
  });

  it('toggles a single model without touching the others', async () => {
    mocks.models = [{ id: 'gpt-6.2-sol', connection_id: 'conn-1', owned_by: 'Demo' }];
    mocks.connections = [{ id: 'conn-1', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = { 'conn-1': prefsResponse() };
    await openFirstPanel();

    await fireEvent.click(screen.getByRole('checkbox', { name: 'Use glm-5.4' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Save selection' }));

    await waitFor(() => expect(mocks.put).toHaveBeenCalledWith(
      '/api/connections/conn-1/model-prefs',
      { enabled: ['gpt-6.2-sol', 'glm-5.4'] }, // rank order, as rendered
    ));
  });

  it('shows a load error with a retry instead of an empty panel', async () => {
    mocks.models = [{ id: 'gpt-6.2-sol', connection_id: 'conn-9', owned_by: 'Demo' }];
    mocks.connections = [{ id: 'conn-9', name: 'Demo Account', format: 'openai', is_active: 1 }];
    mocks.prefs = {}; // GET throws
    render(ModelsPage);
    await fireEvent.click(await screen.findByRole('button', { name: /Demo Account/ }));

    expect(await screen.findByText(/model-prefs unavailable/)).not.toBeNull();
    expect(screen.getByRole('button', { name: 'Retry' })).not.toBeNull();
  });
});
