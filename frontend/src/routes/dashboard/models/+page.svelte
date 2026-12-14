<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '$lib/api';
  import Spinner from '$lib/components/Spinner.svelte';
  import EmptyState from '$lib/components/EmptyState.svelte';
  import { showToast } from '$lib/toast';
  import { formatModelTestError, formatModelTestResponse, type ModelTestResult } from '$lib/model-test-result';
  import { buildCallableCatalog, filterCallableModels, type CallableModel } from '$lib/workflow-consolidation';
  import {
    allSelectableIDs, badgeFor, describeEffective, describeSave, parseRankWeights, selectableModels,
    selectionOf, smartnessSource, summarizeDrift, toggleSelection, topSmartModels, weightsPayload,
    DEFAULT_RANK_WEIGHTS, type ModelPrefsResponse, type ModelPrefsModel, type RankWeights,
  } from '$lib/model-selection';
  import { Search, Copy, Play, TestTube2, Boxes, RefreshCw, Route, Server, ChevronDown, ChevronRight, AlertTriangle, Sparkles, CheckCheck, Eraser, SlidersHorizontal } from 'lucide-svelte';

  let rows = $state<CallableModel[]>([]);
  let loading = $state(true);
  let error = $state('');
  let query = $state('');
  let kind = $state<'all' | 'route' | 'provider'>('all');
  let testing = $state<Record<string, boolean>>({});
  let testResults = $state<Record<string, ModelTestResult>>({});

  // ── Model selection state ────────────────────────────────────────────────
  // One entry per connection that has at least one discovered model. Loaded
  // lazily (on panel open) because each response costs 2 SQL queries per model
  // and a 472-model provider would make the page crawl if we did it eagerly.
  type PrefsState = { loading: boolean; error: string; data: ModelPrefsResponse | null; draft: Set<string>; saving: boolean };
  let prefs = $state<Record<string, PrefsState>>({});
  let openPanels = $state<Record<string, boolean>>({});
  let weights = $state<RankWeights>({ ...DEFAULT_RANK_WEIGHTS });
  let weightsSaving = $state(false);
  let weightsOpen = $state(false);

  const visible = $derived(filterCallableModels(rows, query).filter(row => kind === 'all' || row.kind === kind));
  const counts = $derived({
    all: rows.length,
    route: rows.filter(row => row.kind === 'route').length,
    provider: rows.filter(row => row.kind === 'provider').length,
  });

  // selectableConnections: provider models grouped by connection, so the panel
  // can render one section per provider. Derived from the catalog we already
  // loaded — no extra request.
  const connectionIDs = $derived(
    Array.from(new Set(rows.filter(r => r.kind === 'provider' && r.connectionId).map(r => r.connectionId as string)))
  );

  async function load() {
    loading = true; error = '';
    try {
      const [models, combos, aliases, connections, settings] = await Promise.all([
        api.get<any>('/v1/models'), api.get<any>('/api/combos').catch(() => ({ data: [] })),
        api.get<any>('/api/aliases').catch(() => ({ data: {} })), api.get<any>('/api/connections').catch(() => ({ data: [] })),
        api.get<any>('/api/settings').catch(() => ({ data: {} })),
      ]);
      rows = buildCallableCatalog({
        models: models?.data || [], combos: combos?.data || combos?.combos || [],
        aliases: aliases?.data || {}, connections: connections?.data || [],
      });
      weights = parseRankWeights(settings?.data?.auto_rank_weights);
      // Drop cached panels so a refresh cannot show a stale selection next to
      // freshly re-discovered models.
      prefs = {};
    } catch (e: any) { error = e.message || 'Could not load callable models'; }
    loading = false;
  }

  onMount(load);

  async function togglePanel(connID: string) {
    openPanels[connID] = !openPanels[connID];
    if (openPanels[connID] && !prefs[connID]?.data) await loadPrefs(connID);
  }

  async function loadPrefs(connID: string) {
    prefs[connID] = { loading: true, error: '', data: prefs[connID]?.data ?? null, draft: prefs[connID]?.draft ?? new Set(), saving: false };
    try {
      const resp = await api.get<ModelPrefsResponse>(`/api/connections/${encodeURIComponent(connID)}/model-prefs`);
      const data = normalizePrefs(resp);
      prefs[connID] = { loading: false, error: '', data, draft: new Set(selectionOf(data)), saving: false };
    } catch (e: any) {
      prefs[connID] = { loading: false, error: e.message || 'Could not load model selection', data: null, draft: new Set(), saving: false };
    }
  }

  // normalizePrefs guarantees the arrays exist. The API always sends them, but a
  // proxy or an older backend omitting `drift` must render as "no drift", not as
  // a runtime crash inside the panel.
  function normalizePrefs(resp: ModelPrefsResponse | undefined): ModelPrefsResponse {
    return {
      models: Array.isArray(resp?.models) ? resp!.models : [],
      drift: { missing: resp?.drift?.missing ?? [], new: resp?.drift?.new ?? [] },
      has_prefs: !!resp?.has_prefs,
    };
  }

  function toggleModel(connID: string, modelID: string) {
    const p = prefs[connID];
    if (!p) return;
    prefs[connID] = { ...p, draft: toggleSelection(p.draft, modelID) };
  }

  function selectAll(connID: string) {
    const p = prefs[connID];
    if (!p?.data) return;
    prefs[connID] = { ...p, draft: new Set(allSelectableIDs(p.data.models)) };
  }

  function selectTopSmart(connID: string, n = 3) {
    const p = prefs[connID];
    if (!p?.data) return;
    const ids = topSmartModels(p.data.models, n);
    prefs[connID] = { ...p, draft: new Set(ids) };
    showToast(`Selected the top ${ids.length} model${ids.length === 1 ? '' : 's'} by name-based rank`, 'info', 2600);
  }

  function clearSelection(connID: string) {
    const p = prefs[connID];
    if (!p) return;
    prefs[connID] = { ...p, draft: new Set() };
  }

  async function savePrefs(connID: string) {
    const p = prefs[connID];
    if (!p) return;
    // Rank order for the wire, so the stored set reads like the panel.
    const ordered = (p.data?.models ?? []).map(m => m.model_id).filter(id => p.draft.has(id));
    const body = { enabled: ordered };
    const outcome = describeSave(p.draft);
    prefs[connID] = { ...p, saving: true };
    try {
      const resp = await api.put<{ ok: boolean; enabled: number; explicit: boolean }>(
        `/api/connections/${encodeURIComponent(connID)}/model-prefs`, body);
      showToast(
        outcome.sentEmpty
          ? `Selection cleared — all ${resp?.enabled ?? 0} active models stay eligible`
          : `Saved — ${resp?.enabled ?? ordered.length} model${(resp?.enabled ?? ordered.length) === 1 ? '' : 's'} enabled`,
        'success', 2600,
      );
      await loadPrefs(connID);
    } catch (e: any) {
      showToast(`Could not save model selection: ${e.message || 'request failed'}`, 'error', 6000);
      prefs[connID] = { ...p, saving: false };
    }
  }

  async function saveWeights() {
    weightsSaving = true;
    try {
      await api.put('/api/settings', weightsPayload(weights));
      showToast('Ranking weights saved — applies to the next auto-routed request', 'success', 2600);
    } catch (e: any) {
      showToast(`Could not save ranking weights: ${e.message || 'request failed'}`, 'error', 6000);
    } finally {
      weightsSaving = false;
    }
  }

  function resetWeights() {
    weights = { ...DEFAULT_RANK_WEIGHTS };
  }

  function weightLabel(value: number): string {
    return value.toFixed(2);
  }

  async function copyID(id: string) {
    await navigator.clipboard.writeText(id);
    showToast('Callable ID copied', 'success', 1800);
  }

  async function testModel(row: CallableModel) {
    if (!row.connectionId || row.kind === 'route') return;
    testing[row.rowKey] = true;
    try {
      const result = await api.post<any>('/api/models/test', { model_id: row.id, connection_id: row.connectionId });
      const formatted = formatModelTestResponse(result);
      testResults[row.rowKey] = formatted;
      if (!formatted.ok) notifyTestFailure(formatted);
    } catch (e: any) {
      const formatted = formatModelTestError(e);
      testResults[row.rowKey] = formatted;
      notifyTestFailure(formatted);
    } finally {
      delete testing[row.rowKey];
    }
  }

  function notifyTestFailure(result: ModelTestResult) {
    showToast(`Safe test failed: ${result.message}`, 'error', 6000, {
      code: result.code,
      type: 'model_test_error',
      message: result.detail || result.message,
      httpStatus: result.httpStatus,
      latencyMs: result.latencyMs,
      hint: result.hint,
    });
  }

  function fmtPrice(price: unknown): string {
    if (price == null) return 'Not reported';
    if (typeof price === 'string' || typeof price === 'number') return String(price);
    return Object.entries(price as Record<string, unknown>).map(([k, v]) => `${k}: ${v}`).join(' · ') || 'Not reported';
  }

  function fmtContext(tokens: number): string {
    return tokens > 0 ? tokens.toLocaleString() + ' tokens' : 'Not reported';
  }

  function scoreSourceLabel(m: ModelPrefsModel): string {
    return smartnessSource(m) === 'override' ? 'override' : 'name';
  }
</script>

<svelte:head><title>Models — Lintasan</title></svelte:head>

<div class="catalog-page">
  <header class="catalog-header">
    <div><div class="eyebrow">CALLABLE INVENTORY</div><h2>Models</h2><p>Everything you can call now: routes and provider models. Metadata is shown only when reported by the source.</p></div>
    <button class="btn-secondary" onclick={load} disabled={loading}><RefreshCw size={14} /> Refresh</button>
  </header>

  <section class="catalog-tools" aria-label="Model catalog filters">
    <label class="search"><Search size={16} /><span class="sr-only">Search callable models</span><input bind:value={query} placeholder="Search ID, provider, account, or route…" /></label>
    <div class="filters" role="group" aria-label="Model type">
      {#each [['all','All'], ['route','Aliases & Combos'], ['provider','Provider Models']] as option}
        <button class:active={kind === option[0]} onclick={() => kind = option[0] as typeof kind}>{option[1]} <span>{counts[option[0] as keyof typeof counts]}</span></button>
      {/each}
    </div>
  </section>

  {#if loading}<div class="loading"><Spinner /></div>
  {:else if error}<div class="card"><EmptyState icon={Boxes} title="Models unavailable" description={error} action={load} actionLabel="Retry" /></div>
  {:else if visible.length === 0}<div class="card"><EmptyState icon={Search} title="No callable IDs match" description="Change the search or type filter." /></div>
  {:else}
    {#if kind !== 'route' && connectionIDs.length}
      <section class="selection-shell" aria-label="Per-provider model selection">
        <header class="selection-head">
          <div>
            <div class="eyebrow">AUTO-ROUTING INPUT</div>
            <h3>Model selection</h3>
            <p>Pick which models the <code>auto</code> lanes may use, per provider. Empty = every active model stays eligible. Rank is a guess from the model name, not a benchmark.</p>
          </div>
          <button class="btn-secondary" onclick={() => weightsOpen = !weightsOpen} aria-expanded={weightsOpen}>
            <SlidersHorizontal size={14} /> Ranking weights
          </button>
        </header>

        {#if weightsOpen}
          <div class="weights-panel">
            <p class="weights-note">Composite score weights — higher means that axis decides more. Saved to the <code>auto_rank_weights</code> setting and applied on the next request.</p>
            <div class="weights-grid">
              {#each [
                ['smartness', 'Smartness', 'Name-based capability guess'],
                ['health', 'Health', 'Observed success rate per model'],
                ['latency', 'Latency', 'Faster p50 wins'],
                ['context', 'Context', 'Bigger context window wins'],
                ['cost', 'Cost', 'Cheaper price factor wins'],
                ['uncensored_penalty', 'Uncensored penalty', 'Flat penalty for *-uncensored models'],
              ] as w}
                <label class="weight-row">
                  <span class="weight-name">{w[1]}<em>{w[2]}</em></span>
                  <input type="range" min="0" max="1" step="0.05" bind:value={weights[w[0] as keyof RankWeights]} aria-label={`${w[1]} weight`} />
                  <code>{weightLabel(weights[w[0] as keyof RankWeights])}</code>
                </label>
              {/each}
            </div>
            <div class="weights-actions">
              <button class="btn-secondary" onclick={resetWeights} disabled={weightsSaving}><Eraser size={13} /> Reset to defaults</button>
              <button class="btn-primary" onclick={saveWeights} disabled={weightsSaving}>{weightsSaving ? 'Saving…' : 'Save weights'}</button>
            </div>
          </div>
        {/if}

        <div class="selection-list">
          {#each connectionIDs as connID (connID)}
            {@const panel = prefs[connID]}
            {@const connName = rows.find(r => r.connectionId === connID)?.account || connID}
            {@const modelCount = rows.filter(r => r.connectionId === connID && r.kind === 'provider').length}
            <article class="selection-card" class:open={openPanels[connID]}>
              <button class="selection-toggle" onclick={() => togglePanel(connID)} aria-expanded={!!openPanels[connID]}>
                {#if openPanels[connID]}<ChevronDown size={16} />{:else}<ChevronRight size={16} />{/if}
                <span class="selection-kind">Provider</span>
                <span class="selection-conn">{connName}</span>
                <span class="selection-count">{modelCount} model{modelCount === 1 ? '' : 's'}</span>
                {#if panel?.data}
                  <span class="selection-chip" data-explicit={panel.data.has_prefs}>
                    {panel.data.has_prefs ? `${panel.draft.size} selected` : 'all eligible'}
                  </span>
                {/if}
              </button>

              {#if openPanels[connID]}
                <div class="selection-body">
                  {#if panel?.loading}
                    <div class="selection-loading"><Spinner /></div>
                  {:else if panel?.error}
                    <div class="selection-error"><AlertTriangle size={14} /> {panel.error}
                      <button class="btn-secondary" onclick={() => loadPrefs(connID)}>Retry</button>
                    </div>
                  {:else if panel?.data}
                    {@const drift = summarizeDrift(panel.data.drift, panel.data.has_prefs)}
                    {@const split = selectableModels(panel.data.models)}

                    {#if drift.hasMissing}
                      <div class="drift-strip drift-missing" role="status">
                        <AlertTriangle size={14} />
                        <span><strong>{drift.missingLabel}</strong> — {drift.missingDetail}</span>
                        <em>Selected but no longer advertised. The preference is inert; re-pick a model.</em>
                      </div>
                    {/if}
                    {#if drift.hasNew}
                      <div class="drift-strip drift-new" role="status">
                        <Sparkles size={14} />
                        <span><strong>{drift.newLabel}</strong> — {drift.newDetail}</span>
                        <em>Upstream added these after your last selection, so auto-routing still ignores them.</em>
                      </div>
                    {/if}

                    <div class="selection-summary">
                      <span>{describeEffective(panel.data, panel.draft)}</span>
                      <span class="selection-hint">{describeSave(panel.draft).message}</span>
                    </div>

                    <div class="selection-actions">
                      <button class="btn-secondary" onclick={() => selectAll(connID)}><CheckCheck size={13} /> Select all</button>
                      <button class="btn-secondary" onclick={() => selectTopSmart(connID, 3)}><Sparkles size={13} /> Top-3 smartest</button>
                      <button class="btn-secondary" onclick={() => clearSelection(connID)}><Eraser size={13} /> Clear (= all)</button>
                      <button class="btn-primary" onclick={() => savePrefs(connID)} disabled={panel.saving}>{panel.saving ? 'Saving…' : 'Save selection'}</button>
                    </div>

                    <ul class="selection-models">
                      {#each split.selectable as m (m.model_id)}
                        {@const badge = badgeFor(m)}
                        <li class="selection-model" class:enabled={panel.draft.has(m.model_id)}>
                          <label>
                            <input type="checkbox" checked={panel.draft.has(m.model_id)} onchange={() => toggleModel(connID, m.model_id)} aria-label={`Use ${m.model_id}`} />
                            <span class="m-id"><code>{m.model_id}</code>
                              {#if m.explicit}<span class="m-explicit" title="Stored in connection_model_prefs">explicit</span>{/if}
                            </span>
                          </label>
                          <span class="m-rank" title={`rank ${m.rank.toFixed(2)} · score ${m.score.toFixed(3)} · source ${scoreSourceLabel(m)}`}>
                            <span class="m-rank-bar" style={`--fill:${Math.round(m.rank * 100)}%`}></span>
                            <code>{m.rank.toFixed(2)}</code>
                          </span>
                          <span class="m-badge" data-kind={badge.kind} title={badge.title}>{badge.label}</span>
                          <span class="m-meta">{fmtContext(m.context_window)}</span>
                          <span class="m-meta">{m.price_factor > 0 ? `${m.price_factor.toFixed(2)}x price` : 'price n/a'}</span>
                        </li>
                      {/each}
                      {#each split.disabled as m (m.model_id)}
                        {@const badge = badgeFor(m)}
                        <li class="selection-model disabled">
                          <label>
                            <input type="checkbox" disabled aria-label={`${m.model_id} is inactive upstream`} />
                            <span class="m-id"><code>{m.model_id}</code><span class="m-explicit">inactive</span></span>
                          </label>
                          <span class="m-rank"><code>{m.rank.toFixed(2)}</code></span>
                          <span class="m-badge" data-kind={badge.kind} title={badge.title}>{badge.label}</span>
                          <span class="m-meta">retired upstream</span>
                        </li>
                      {/each}
                    </ul>
                  {/if}
                </div>
              {/if}
            </article>
          {/each}
        </div>
      </section>
    {/if}

    <div class="model-grid">
      {#each visible as row (row.rowKey)}
        <article class="model-card">
          <div class="model-top">
            <div class="kind-icon">{#if row.kind === 'route'}<Route size={18} />{:else}<Server size={18} />{/if}</div>
            <div class="identity"><code>{row.id}</code><span>{row.kind === 'route' ? 'Alias / combo' : 'Provider model'}</span></div>
            <span class="health" data-health={testResults[row.rowKey]?.ok ? 'healthy' : row.health}>{testResults[row.rowKey] ? (testResults[row.rowKey].ok ? 'verified' : 'failed') : row.health}</span>
          </div>
          <dl>
            <div><dt>Route / provider</dt><dd>{row.route || row.provider || 'Not reported'}</dd></div>
            <div><dt>Account</dt><dd>{row.account || 'Not reported'}</dd></div>
            <div><dt>Context</dt><dd>{row.contextWindow ? row.contextWindow.toLocaleString() + ' tokens' : 'Not reported'}</dd></div>
            <div><dt>Price</dt><dd>{fmtPrice(row.price)}</dd></div>
            <div><dt>Capabilities</dt><dd>{row.capabilities.length ? row.capabilities.join(', ') : (row.supportsStreaming === false ? 'Non-streaming' : 'Not reported')}</dd></div>
          </dl>
          {#if testResults[row.rowKey]}
            {@const result = testResults[row.rowKey]}
            <div class="test-result" class:failed={!result.ok} role="status" aria-live="polite">
              <div class="test-result-head">
                <strong>{result.message}</strong>
                <div class="test-result-meta">
                  <code>{result.code}</code>
                  {#if result.httpStatus !== undefined}<span>HTTP {result.httpStatus}</span>{/if}
                  {#if result.latencyMs !== undefined}<span>{result.latencyMs} ms</span>{/if}
                </div>
              </div>
              {#if result.detail}<p>{result.detail}</p>{/if}
              {#if result.hint}<p class="test-result-hint">{result.hint}</p>{/if}
            </div>
          {/if}
          {#if row.connectionId && row.kind !== 'route'}
            <div class="actions">
              <button class="btn-secondary" onclick={() => copyID(row.id)}><Copy size={13} /> Copy ID</button>
              <button class="btn-secondary" onclick={() => testModel(row)} disabled={!!testing[row.rowKey]}><TestTube2 size={13} /> {testing[row.rowKey] ? 'Testing…' : 'Safe test'}</button>
              <button class="btn-secondary" onclick={() => togglePanel(row.connectionId as string)}><SlidersHorizontal size={13} /> Select models</button>
              <a class="btn-primary" href={`/dashboard/playground?model=${encodeURIComponent(row.id)}`}><Play size={13} /> Playground</a>
            </div>
          {:else}
            <div class="actions">
              <button class="btn-secondary" onclick={() => copyID(row.id)}><Copy size={13} /> Copy ID</button>
              <a class="btn-primary" href={`/dashboard/playground?model=${encodeURIComponent(row.id)}`}><Play size={13} /> Playground</a>
            </div>
          {/if}
        </article>
      {/each}
    </div>
  {/if}
</div>

<style>
  .catalog-page{display:flex;flex-direction:column;gap:18px}.catalog-header{display:flex;justify-content:space-between;align-items:flex-start;gap:16px}.catalog-header h2{font-size:24px;font-weight:750;color:var(--color-fg-0);margin:2px 0}.catalog-header p{font-size:13px;color:var(--color-fg-2);max-width:720px}.eyebrow{font-size:10px;font-weight:800;letter-spacing:.12em;color:var(--color-primary)}.catalog-tools{position:sticky;top:calc(var(--header-h) + 8px);z-index:15;background:color-mix(in srgb,var(--color-bg-body) 92%,transparent);backdrop-filter:blur(12px);padding:10px;border:1px solid var(--color-border);border-radius:12px;display:flex;gap:12px;flex-wrap:wrap}.search{display:flex;align-items:center;gap:8px;flex:1;min-width:240px;background:var(--color-bg-card);border:1px solid var(--color-border);border-radius:9px;padding:0 11px;color:var(--color-fg-3)}.search input{border:0;outline:0;background:transparent;color:var(--color-fg-0);padding:9px 0;width:100%;font-size:13px}.filters{display:flex;gap:5px;flex-wrap:wrap}.filters button{border:1px solid var(--color-border);background:var(--color-bg-card);color:var(--color-fg-2);padding:7px 10px;border-radius:8px;font-size:11px;cursor:pointer}.filters button.active{background:var(--color-primary-light);border-color:var(--color-primary);color:var(--color-primary)}.filters span{font-family:var(--font-mono);opacity:.75}.model-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(340px,1fr));gap:12px}.model-card{background:var(--color-bg-card);border:1px solid var(--color-border);border-radius:12px;padding:15px;display:flex;flex-direction:column;gap:13px}.model-top{display:flex;align-items:center;gap:10px}.kind-icon{width:34px;height:34px;border-radius:9px;background:var(--color-primary-light);color:var(--color-primary);display:grid;place-items:center}.identity{min-width:0;flex:1}.identity code{display:block;overflow:hidden;text-overflow:ellipsis;font-size:12px;font-weight:650;color:var(--color-fg-0)}.identity span{font-size:10px;color:var(--color-fg-3)}.health{font-size:10px;padding:3px 7px;border-radius:999px;background:var(--color-border-light);color:var(--color-fg-2)}.health[data-health=healthy],.health[data-health=verified]{background:var(--color-success-light);color:var(--color-success)}dl{display:grid;grid-template-columns:1fr 1fr;gap:9px;margin:0}dl div{min-width:0}dt{font-size:9px;text-transform:uppercase;letter-spacing:.06em;color:var(--color-fg-3)}dd{margin:2px 0 0;font-size:11px;color:var(--color-fg-1);overflow-wrap:anywhere}.actions{display:flex;gap:7px;flex-wrap:wrap;margin-top:auto}.actions a{text-decoration:none}.test-result{font-size:11px;padding:7px 9px;border-radius:7px;background:var(--color-success-light);color:var(--color-success)}.test-result.failed{background:var(--color-error-light);color:var(--color-error)}.loading{padding:60px;display:grid;place-items:center}.sr-only{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0,0,0,0)}@media(max-width:640px){.catalog-header{flex-direction:column}.catalog-tools{top:8px}.model-grid{grid-template-columns:1fr}dl{grid-template-columns:1fr}}
  .test-result{display:flex;flex-direction:column;gap:6px;padding:10px 12px;border:1px solid color-mix(in srgb,var(--color-success) 35%,var(--color-border));border-radius:9px;background:color-mix(in srgb,var(--color-success-light) 62%,var(--color-bg-card));color:var(--color-fg-1);overflow-wrap:anywhere}.test-result.failed{border-color:color-mix(in srgb,var(--color-error) 38%,var(--color-border));background:color-mix(in srgb,var(--color-error-light) 62%,var(--color-bg-card))}.test-result-head{display:flex;align-items:flex-start;justify-content:space-between;gap:10px}.test-result-head strong{font-size:12px;color:var(--color-fg-0)}.test-result-meta{display:flex;align-items:center;justify-content:flex-end;gap:5px;flex-wrap:wrap}.test-result-meta code,.test-result-meta span{font-size:10px;line-height:1;padding:4px 6px;border:1px solid var(--color-border);border-radius:999px;background:color-mix(in srgb,var(--color-bg-card) 72%,transparent);color:var(--color-fg-2)}.test-result p{margin:0;font-size:11px;line-height:1.45}.test-result-hint{color:var(--color-fg-2)}.test-result-hint::before{content:'Hint: ';font-weight:700;color:var(--color-fg-1)}

  /* ── Model selection panel ───────────────────────────────────────────── */
  .selection-shell{display:flex;flex-direction:column;gap:12px;padding:16px;border:1px solid var(--color-border);border-radius:14px;background:linear-gradient(180deg,color-mix(in srgb,var(--color-primary-light) 55%,var(--color-bg-card)) 0%,var(--color-bg-card) 120px);box-shadow:var(--shadow)}
  .selection-head{display:flex;align-items:flex-start;justify-content:space-between;gap:14px;flex-wrap:wrap}
  .selection-head h3{font-size:16px;font-weight:720;color:var(--color-fg-0);margin:2px 0 3px}
  .selection-head p{font-size:12px;color:var(--color-fg-2);margin:0;max-width:640px}
  .selection-head code{font-size:11px;padding:1px 5px;border-radius:5px;background:var(--color-border-light);color:var(--color-fg-1)}

  .weights-panel{border:1px solid var(--color-border);border-radius:11px;background:var(--color-bg-elevated);padding:13px;display:flex;flex-direction:column;gap:11px}
  .weights-note{margin:0;font-size:11px;color:var(--color-fg-2)}
  .weights-note code{font-size:10px;padding:1px 5px;border-radius:5px;background:var(--color-border-light);color:var(--color-fg-1)}
  .weights-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(240px,1fr));gap:9px 16px}
  .weight-row{display:grid;grid-template-columns:1fr 92px 38px;align-items:center;gap:9px;font-size:11px}
  .weight-name{display:flex;flex-direction:column;color:var(--color-fg-1);font-weight:600;line-height:1.3}
  .weight-name em{font-weight:400;font-style:normal;font-size:10px;color:var(--color-fg-3)}
  .weight-row input[type=range]{width:100%;height:16px;accent-color:var(--color-primary);cursor:pointer}
  .weight-row code{font-size:11px;text-align:right;color:var(--color-fg-2)}
  .weights-actions{display:flex;gap:8px;justify-content:flex-end;flex-wrap:wrap}

  .selection-list{display:flex;flex-direction:column;gap:8px}
  .selection-card{border:1px solid var(--color-border);border-radius:11px;background:var(--color-bg-card);overflow:hidden}
  .selection-card.open{border-color:color-mix(in srgb,var(--color-primary) 42%,var(--color-border))}
  .selection-toggle{display:flex;align-items:center;gap:10px;width:100%;padding:11px 13px;background:transparent;border:0;cursor:pointer;color:var(--color-fg-1);font-size:12px;text-align:left}
  .selection-toggle:hover{background:var(--color-bg-sidebar-hover)}
  .selection-conn{font-weight:680;color:var(--color-fg-0);min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .selection-count{font-size:10px;color:var(--color-fg-3);font-family:var(--font-mono)}
  .selection-chip{margin-left:auto;font-size:10px;padding:3px 8px;border-radius:999px;background:var(--color-border-light);color:var(--color-fg-2);white-space:nowrap}
  .selection-chip[data-explicit=true]{background:var(--color-primary-light);color:var(--color-primary);font-weight:650}

  .selection-body{padding:0 13px 13px;display:flex;flex-direction:column;gap:10px}
  .selection-loading{display:grid;place-items:center;padding:24px}
  .selection-error{display:flex;align-items:center;gap:8px;font-size:11px;padding:9px 11px;border-radius:8px;background:var(--color-error-light);color:var(--color-error)}
  .selection-error button{margin-left:auto}

  .drift-strip{display:flex;align-items:flex-start;gap:8px;padding:9px 11px;border-radius:9px;font-size:11px;line-height:1.45}
  .drift-strip strong{font-weight:700}
  .drift-strip em{display:block;font-style:normal;font-size:10px;opacity:.85}
  .drift-strip span{display:flex;flex-direction:column;min-width:0}
  .drift-missing{background:var(--color-warning-light);color:var(--color-warning);border:1px solid color-mix(in srgb,var(--color-warning) 30%,var(--color-border))}
  .drift-new{background:var(--color-info-light);color:var(--color-info);border:1px solid color-mix(in srgb,var(--color-info) 28%,var(--color-border))}

  .selection-summary{display:flex;justify-content:space-between;gap:12px;flex-wrap:wrap;font-size:11px;color:var(--color-fg-1);padding:8px 10px;border-radius:8px;background:var(--color-border-light)}
  .selection-summary span:first-child{font-weight:680;color:var(--color-fg-0)}
  .selection-hint{color:var(--color-fg-2)}

  .selection-actions{display:flex;gap:7px;flex-wrap:wrap}
  .selection-actions .btn-primary{margin-left:auto}

  .selection-models{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:3px;max-height:420px;overflow-y:auto}
  .selection-model{display:grid;grid-template-columns:minmax(0,1fr) 104px 88px minmax(0,120px) minmax(0,92px);align-items:center;gap:9px;padding:6px 8px;border-radius:7px;font-size:11px;border:1px solid transparent}
  .selection-model:hover{background:var(--color-bg-sidebar-hover)}
  .selection-model.enabled{background:color-mix(in srgb,var(--color-primary-light) 72%,var(--color-bg-card));border-color:color-mix(in srgb,var(--color-primary) 22%,var(--color-border))}
  .selection-model.disabled{opacity:.62}
  .selection-model label{display:flex;align-items:center;gap:7px;min-width:0;cursor:pointer}
  .selection-model input[type=checkbox]{width:14px;height:14px;accent-color:var(--color-primary);cursor:pointer;flex-shrink:0}
  .m-id{display:flex;align-items:center;gap:6px;min-width:0}
  .m-id code{overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-size:11px;color:var(--color-fg-0)}
  .m-explicit{font-size:9px;font-weight:700;letter-spacing:.04em;padding:2px 5px;border-radius:999px;background:var(--color-primary-light);color:var(--color-primary);white-space:nowrap}
  .m-rank{display:flex;align-items:center;gap:6px}
  .m-rank-bar{position:relative;flex:1;height:4px;border-radius:999px;background:var(--color-border);overflow:hidden}
  .m-rank-bar::after{content:'';position:absolute;inset:0 auto 0 0;width:var(--fill,0%);border-radius:999px;background:linear-gradient(90deg,var(--color-primary),color-mix(in srgb,var(--color-primary) 45%,var(--color-success)))}
  .m-rank code{font-size:10px;color:var(--color-fg-2);min-width:30px;text-align:right}
  .m-badge{font-size:9px;font-weight:650;padding:2px 6px;border-radius:999px;text-align:center;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
  .m-badge[data-kind=alive]{background:var(--color-success-light);color:var(--color-success)}
  .m-badge[data-kind=dead]{background:var(--color-error-light);color:var(--color-error)}
  .m-badge[data-kind=cold]{background:var(--color-warning-light);color:var(--color-warning)}
  .m-meta{font-size:10px;color:var(--color-fg-3);overflow:hidden;text-overflow:ellipsis;white-space:nowrap}

  @media(max-width:900px){
    .selection-model{grid-template-columns:minmax(0,1fr) 88px 80px;row-gap:4px}
    .selection-model .m-meta{display:none}
  }
</style>
