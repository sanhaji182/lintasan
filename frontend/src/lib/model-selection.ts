// Model-selection helpers for the dashboard's "Model selection" panel.
//
// Everything here is pure so the panel's decisions are unit-testable without a
// DOM: which badge a model gets, how drift is summarised, what "top-3 smart"
// means, and how the save button should read. The +page.svelte file then only
// renders these decisions.
//
// WHY A SEPARATE MODULE: the three rules below are the ones that can silently
// mislead an operator, and each is trivially testable in isolation:
//
//  1. A model with attempts === 0 is COLD, not alive. It has never been called,
//     so its "success rate" is an assumption. Painting it green would tell the
//     operator a guess was a measurement.
//  2. An empty selection means EVERYTHING (opt-in default), never "nothing".
//     The label must say so, because the same empty array is also what an
//     accidental "clear all" produces.
//  3. drift.new is only meaningful once the user has chosen something. Before
//     that every model is implicitly eligible and "new" would be noise.

export type ModelHealthView = {
  alive: boolean;
  success_rate: number;
  attempts: number;
  latency_ms?: number;
  last_error_code?: string;
};

export type ModelPrefsModel = {
  model_id: string;
  is_active: boolean;
  enabled: boolean;
  explicit: boolean;
  context_window: number;
  price_factor: number;
  health: ModelHealthView;
  rank: number;
  score: number;
  rank_boost: number;
  quality_override?: number | null;
  note?: string;
};

export type ModelPrefsDrift = {
  missing: string[];
  new: string[];
};

export type ModelPrefsResponse = {
  models: ModelPrefsModel[];
  drift: ModelPrefsDrift;
  has_prefs: boolean;
};

export type BadgeKind = 'alive' | 'dead' | 'cold';

export type ModelBadge = {
  kind: BadgeKind;
  label: string;
  // title carries the reason, so hovering explains a badge instead of leaving
  // the operator to guess why a model is red.
  title: string;
};

// badgeFor classifies one model for the panel.
//
// Order matters: an inactive model is reported as dead regardless of history,
// because it cannot be selected at all — showing "alive" next to a disabled
// checkbox would be the more confusing of the two lies.
export function badgeFor(model: ModelPrefsModel): ModelBadge {
  const h = model.health || { alive: true, success_rate: 0.8, attempts: 0 };
  if (!model.is_active) {
    return { kind: 'dead', label: 'inactive', title: 'Upstream currently reports this model as inactive.' };
  }
  if (!h.alive) {
    const code = (h.last_error_code || '').trim();
    const rate = Number.isFinite(h.success_rate) ? Math.round(h.success_rate * 100) : 0;
    return {
      kind: 'dead',
      label: code ? `dead (${code})` : 'dead',
      title: code
        ? `Upstream rejected this model (${code}); ${rate}% success over ${h.attempts} attempts.`
        : `${rate}% success over ${h.attempts} attempts.`,
    };
  }
  if (!h.attempts) {
    return {
      kind: 'cold',
      label: 'cold',
      title: 'No requests recorded yet — the health score is an assumption, not a measurement.',
    };
  }
  const rate = Math.round((h.success_rate ?? 0) * 100);
  return {
    kind: 'alive',
    label: `alive ${rate}%`,
    title: `${rate}% success over ${h.attempts} attempts${h.latency_ms ? `, p50 ${Math.round(h.latency_ms)} ms` : ''}.`,
  };
}

// smartnessSource reports where a model's rank score came from. The plan requires
// the UI to be honest that the ranking is a guess derived from the NAME unless an
// operator override is set.
export function smartnessSource(model: ModelPrefsModel): 'override' | 'name' {
  return typeof model.quality_override === 'number' ? 'override' : 'name';
}

export type DriftSummary = {
  missingCount: number;
  newCount: number;
  missingLabel: string;
  newLabel: string;
  missingDetail: string;
  newDetail: string;
  // hasMissing / hasNew drive whether a strip renders at all. A permanent empty
  // strip trains people to ignore the area.
  hasMissing: boolean;
  hasNew: boolean;
};

// summarizeDrift turns the two id lists into the two banner strips.
//
// drift.new is suppressed unless the connection actually has preferences: with no
// preference rows every active model is implicitly selected, so "12 models not
// selected yet" would be false — all 12 ARE in effect.
export function summarizeDrift(drift: ModelPrefsDrift | undefined, hasPrefs: boolean): DriftSummary {
  const missing = drift?.missing ?? [];
  const fresh = hasPrefs ? (drift?.new ?? []) : [];
  return {
    missingCount: missing.length,
    newCount: fresh.length,
    missingLabel: missing.length === 1
      ? '1 selected model is gone from upstream'
      : `${missing.length} selected models are gone from upstream`,
    newLabel: fresh.length === 1
      ? '1 new model has not been selected yet'
      : `${fresh.length} new models have not been selected yet`,
    missingDetail: missing.join(', '),
    newDetail: fresh.join(', '),
    hasMissing: missing.length > 0,
    hasNew: fresh.length > 0,
  };
}

// selectableModels returns the models a checkbox may offer. Inactive models stay
// listed (the operator needs to see what upstream retired) but cannot be enabled.
export function selectableModels(models: ModelPrefsModel[]): { selectable: ModelPrefsModel[]; disabled: ModelPrefsModel[] } {
  const selectable: ModelPrefsModel[] = [];
  const disabled: ModelPrefsModel[] = [];
  for (const m of models) (m.is_active ? selectable : disabled).push(m);
  return { selectable, disabled };
}

// selectionOf returns the ids the user currently has enabled, in rank order.
//
// When the connection has NO preference rows the effective selection is "every
// active model" — the checkbox list must still render as ticked, otherwise the
// panel would claim nothing is selected while routing uses everything.
export function selectionOf(resp: ModelPrefsResponse | undefined): string[] {
  if (!resp) return [];
  return resp.models.filter(m => m.enabled).map(m => m.model_id);
}

// topSmartModels returns the N highest-ranked selectable models.
//
// "Smart" is the name heuristic's ordering (rank is a positional percentile over
// the same sort), so this is a shortcut for "the first N checkboxes", not a
// benchmark result. Inactive models are skipped: selecting them would store a
// preference that resolves to nothing.
export function topSmartModels(models: ModelPrefsModel[], n = 3): string[] {
  return models
    .filter(m => m.is_active)
    .slice() // rank desc, but sort defensively: the API already orders, tests may not
    .sort((a, b) => b.rank - a.rank)
    .slice(0, Math.max(0, n))
    .map(m => m.model_id);
}

// allSelectableIDs returns every active model id — the "Select all" button.
export function allSelectableIDs(models: ModelPrefsModel[]): string[] {
  return models.filter(m => m.is_active).map(m => m.model_id);
}

// toggleSelection returns a NEW set with id flipped, so Svelte's state binding
// observes a change (mutating in place would not re-render the summary line).
export function toggleSelection(current: Set<string>, id: string): Set<string> {
  const next = new Set(current);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  return next;
}

export type SaveOutcome = {
  // sentEmpty is true when the request body was {"enabled": []} — the restore
  // path. The toast must say "restored" instead of "saved", because the operator
  // who unchecked everything needs to know the provider was NOT emptied.
  sentEmpty: boolean;
  message: string;
};

// describeSave explains what a save with this draft will DO, before it is sent.
// Rendered next to the button so "0 selected" can never be read as "no models".
export function describeSave(draft: Set<string>): SaveOutcome {
  const n = draft.size;
  if (n === 0) {
    return {
      sentEmpty: true,
      message: 'Empty selection = every active model stays eligible for auto-routing.',
    };
  }
  return {
    sentEmpty: false,
    message: n === 1 ? 'Auto-routing will use exactly this 1 model.' : `Auto-routing will use exactly these ${n} models.`,
  };
}

// describeEffective renders the "N of M enabled" summary line.
export function describeEffective(resp: ModelPrefsResponse | undefined, draft: Set<string>): string {
  if (!resp) return '';
  const total = resp.models.filter(m => m.is_active).length;
  if (draft.size === 0) return `All ${total} active models enabled`;
  return `${draft.size} of ${total} active models enabled`;
}

// RankWeights mirrors combo.RankWeights in Go (internal/combo/rank.go). Kept as
// the exact JSON shape the `auto_rank_weights` setting stores, so the slider
// writes a value the backend parses without translation.
export type RankWeights = {
  smartness: number;
  health: number;
  latency: number;
  context: number;
  cost: number;
  uncensored_penalty: number;
};

export const DEFAULT_RANK_WEIGHTS: RankWeights = {
  smartness: 0.6,
  health: 0.25,
  latency: 0.1,
  context: 0.05,
  cost: 0.1,
  uncensored_penalty: 0.1,
};

// parseRankWeights reads the `auto_rank_weights` setting.
//
// Settings are stored as strings; the dashboard may also have the value absent
// (never tuned). Anything malformed falls back to the shipped defaults rather
// than to zeros — a zeroed weight would make the sliders silently arbitrary,
// which is worse than showing the real defaults.
export function parseRankWeights(raw: unknown): RankWeights {
  if (typeof raw !== 'string' || !raw.trim()) {
    if (raw && typeof raw === 'object') return coerceWeights(raw as Record<string, unknown>);
    return { ...DEFAULT_RANK_WEIGHTS };
  }
  try {
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object') return { ...DEFAULT_RANK_WEIGHTS };
    return coerceWeights(parsed as Record<string, unknown>);
  } catch {
    return { ...DEFAULT_RANK_WEIGHTS };
  }
}

function coerceWeights(obj: Record<string, unknown>): RankWeights {
  const out: RankWeights = { ...DEFAULT_RANK_WEIGHTS };
  for (const key of Object.keys(DEFAULT_RANK_WEIGHTS) as (keyof RankWeights)[]) {
    const v = obj[key];
    if (typeof v === 'number' && Number.isFinite(v) && v >= 0) out[key] = v;
  }
  return out;
}

// weightsPayload builds the PUT /api/settings body. Stored as a JSON string,
// which is what the handler writes and what rankWeights() unmarshals.
export function weightsPayload(w: RankWeights): { auto_rank_weights: string } {
  return { auto_rank_weights: JSON.stringify(w) };
}
