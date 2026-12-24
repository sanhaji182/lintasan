<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '$lib/api';
  import { confirmAction } from '$lib/confirm';
  import { captureOneTimeSecret, clearOneTimeSecret, maskedKeyLabel, type OneTimeSecret } from '$lib/api-key-secret';
  import Spinner from '$lib/components/Spinner.svelte';
  import EmptyState from '$lib/components/EmptyState.svelte';
  import { showToast } from '$lib/toast';
  import { Key, Plus, Copy, Trash2, X, Check, AlertCircle, ShieldAlert, LockKeyhole, SlidersHorizontal } from 'lucide-svelte/icons';
  import { formatJakartaTimestamp } from '$lib/time';
  import ModelAccessPicker, { type PickerModel } from '$lib/components/ModelAccessPicker.svelte';

  let keys = $state<any[]>([]);
  let loading = $state(true);
  let error = $state('');
  let showForm = $state(false);
  let creating = $state(false);
  let newKeyName = $state('');
  let oneTimeSecret = $state<OneTimeSecret | null>(null);
  let secretCopied = $state(false);
  let secretAcknowledged = $state(false);

  // Model-access editor (shared by the create card and the per-key dialog).
  let policyKey = $state<any | null>(null);
  let policyModels = $state<string[]>([]);
  let savingPolicy = $state(false);
  let catalogue = $state<PickerModel[]>([]);
  let aliasNames = $state<string[]>([]);
  let catalogLoading = $state(false);

  // The gateway can serve ~1000 distinct models across ~3000 connection rows, so
  // the picker browses a deduped catalogue (id + which connections serve it)
  // instead of asking the operator to type an id from memory. A typed id that no
  // connection serves is flagged, because a typo used to be stored silently and
  // produced a key that could call nothing.
  async function ensureCatalog() {
    if (catalogue.length || catalogLoading) return;
    catalogLoading = true;
    try {
      // Routes the operator can allowlist are aliases AND combos. Combos are the
      // ones actually in use here (aliases is legitimately empty), so offering
      // only aliases would hide routes like `cepat` or `coding`.
      const [modelsRes, aliasesRes, combosRes] = await Promise.all([
        api.get<any>('/api/models/discovered').catch(() => ({ data: [] })),
        api.get<any>('/api/aliases').catch(() => ({ data: {} })),
        api.get<any>('/api/combos').catch(() => ({ data: [] }))
      ]);
      const byId = new Map<string, { sources: Set<string>; count: number }>();
      for (const row of modelsRes.data || []) {
        const id = String(row.model_id || row.id || '').trim();
        if (!id) continue;
        const source = String(row.connection_name || row.owned_by || row.provider || '').trim();
        const entry = byId.get(id) || { sources: new Set<string>(), count: 0 };
        if (source) entry.sources.add(source);
        entry.count += 1;
        byId.set(id, entry);
      }
      catalogue = [...byId.entries()].map(([id, v]) => ({
        id,
        sources: [...v.sources].slice(0, 4),
        count: v.count
      }));

      const rawAliases = aliasesRes?.data ?? {};
      const aliasList = Array.isArray(rawAliases)
        ? rawAliases.map((a: any) => a?.name ?? a?.alias ?? '')
        : Object.keys(rawAliases);
      const rawCombos = combosRes?.data ?? [];
      const comboList = (Array.isArray(rawCombos) ? rawCombos : []).map((c: any) => c?.name ?? '');
      aliasNames = [...new Set([...aliasList, ...comboList].map((x: any) => String(x).trim()).filter(Boolean))];
    } catch {
      catalogue = [];
      aliasNames = [];
    } finally {
      catalogLoading = false;
    }
  }

  function openPolicy(k: any) {
    policyKey = k;
    policyModels = Array.isArray(k.allowed_models) ? [...k.allowed_models] : [];
    void ensureCatalog();
  }

  function closePolicy() {
    policyKey = null;
    policyModels = [];
  }

  async function savePolicy() {
    if (!policyKey || savingPolicy) return;
    savingPolicy = true;
    try {
      await api.patch('/api/keys/' + policyKey.id, { allowed_models: policyModels });
      showToast(
        policyModels.length
          ? `Model access updated (${policyModels.length} allowed)`
          : 'Model access cleared — all models permitted',
        'success'
      );
      closePolicy();
      await loadKeys();
    } catch (e: any) {
      showToast(e.message || 'Failed to update model access', 'error');
    } finally {
      savingPolicy = false;
    }
  }

  const summary = $derived({
    total: keys.length,
    active: keys.filter(k => k.is_active !== false).length,
    // Log rows attributed to issued keys. These are upstream ATTEMPTS, not client
    // requests: one turn that fails over across three connections writes three
    // rows. Labelled "attempts" everywhere so a key serving one flaky turn does
    // not read as three times the traffic. Rows written before key attribution
    // existed are unattributable and deliberately excluded — counting them would
    // inflate every key's share.
    attempts: keys.reduce((n, k) => n + (k.usage?.requests || 0), 0),
    silent: keys.filter(k => (k.usage?.requests || 0) === 0).length
  });

  // lastUsedLabel renders a key's most recent attributed request. "Never" is a
  // real answer (an issued key that has not been used) and must not be blanked,
  // because a blank cell reads as "not loaded".
  function lastUsedLabel(usage: any): string {
    if (!usage?.last_used) return 'Never';
    return formatJakartaTimestamp(usage.last_used);
  }

  async function loadKeys() {
    const res = await api.get<any>('/api/keys');
    keys = res.data || [];
  }

  onMount(async () => {
    try {
      await loadKeys();
    } catch (e: any) {
      error = e.message || 'Failed to load API keys';
    } finally {
      loading = false;
    }
  });

  async function createKey() {
    if (!newKeyName.trim() || creating) return;
    creating = true;
    try {
      const created = await api.post<any>('/api/keys', {
        action: 'create',
        name: newKeyName.trim(),
        allowed_models: policyModels
      });
      oneTimeSecret = captureOneTimeSecret(created);
      if (!oneTimeSecret) throw new Error('The server did not return the new key. Revoke it and create another key.');
      secretCopied = false;
      secretAcknowledged = false;
      showForm = false;
      newKeyName = '';
      policyModels = [];
      await loadKeys();
      showToast('API key created. Copy the one-time secret now.', 'success');
    } catch (e: any) {
      showToast(e.message || 'Failed to create API key', 'error');
    } finally {
      creating = false;
    }
  }

  async function copySecret(secret: string) {
    try {
      await navigator.clipboard.writeText(secret);
      secretCopied = true;
      showToast('Full API key copied', 'success');
    } catch {
      showToast('Could not copy automatically. Select and copy the key manually.', 'error');
    }
  }

  async function copyCurrentSecret() {
    if (oneTimeSecret) await copySecret(oneTimeSecret.value);
  }

  function dismissSecret() {
    if (!secretAcknowledged) return;
    oneTimeSecret = clearOneTimeSecret();
    secretCopied = false;
    secretAcknowledged = false;
  }

  async function deleteKey(id: string) {
    if (!(await confirmAction({
      title: 'Delete this API key?',
      detail: 'Clients using this key will lose access immediately. This cannot be undone.',
      confirmLabel: 'Delete key',
      tone: 'danger'
    }))) return;
    try {
      await api.delete('/api/keys/' + id);
      keys = keys.filter(k => k.id !== id);
      showToast('API key deleted', 'success');
    } catch (e: any) {
      showToast(e.message || 'Failed to delete API key', 'error');
    }
  }
</script>

<svelte:head><title>API Keys — Lintasan</title></svelte:head>

<div class="keys-page">
  <section class="hero-card">
    <div class="hero-icon"><Key size={23} /></div>
    <div>
      <div class="eyebrow">Gateway credentials</div>
      <h1>API Keys</h1>
      <p>Create keys for OpenAI-compatible clients. For security, each full secret is shown exactly once.</p>
    </div>
    <button class="btn-primary create-button" onclick={() => {
    showForm = !showForm;
    if (showForm) { policyModels = []; void ensureCatalog(); }
  }}>
      {#if showForm}<X size={16} />{:else}<Plus size={16} />{/if}
      {showForm ? 'Cancel' : 'Create Key'}
    </button>
  </section>

  <div class="summary-grid">
    <div class="summary-card"><span>Total keys</span><strong>{summary.total}</strong></div>
    <div class="summary-card active"><span>Active</span><strong>{summary.active}</strong></div>
    <div class="summary-card"><span>Attributed attempts</span><strong>{summary.attempts.toLocaleString()}</strong></div>
    <div class="summary-card security"><span>Never used</span><strong>{summary.silent}</strong></div>
  </div>

  {#if showForm}
    <section class="create-card">
      <div class="create-intro"><strong>Name this key</strong><span>Use a purpose such as “Production API” or “CI deploy”.</span></div>
      <div class="create-controls">
        <label class="sr-only" for="new-key-name">Key name</label>
        <input id="new-key-name" class="input-field" bind:value={newKeyName} placeholder="e.g. Production API" autocomplete="off" onkeydown={(e) => e.key === 'Enter' && createKey()} />
        <button class="btn-primary" onclick={createKey} disabled={creating || !newKeyName.trim()}>{creating ? 'Creating…' : 'Create key'}</button>
      </div>
      <div class="model-access">
        <div class="model-access-head">
          <strong>Model access</strong>
          <span>Pick from models this gateway actually serves. Leave empty to permit every model.</span>
        </div>
        <ModelAccessPicker
          models={catalogue}
          aliases={aliasNames}
          selected={policyModels}
          loading={catalogLoading}
          onchange={(next) => (policyModels = next)}
        />
      </div>
    </section>
  {/if}

  {#if loading}
    <Spinner />
  {:else if error}
    <div class="card"><EmptyState icon={AlertCircle} title="Failed to load API keys" description={error} action={async () => { loading = true; error = ''; try { await loadKeys(); } catch (e: any) { error = e.message || 'Failed to load API keys'; } loading = false; }} actionLabel="Retry" /></div>
  {:else if keys.length === 0}
    <div class="card"><EmptyState icon={Key} title="No gateway API keys" description="Create a gateway API key for OpenAI-compatible client access. Provider credentials stay under Connections." action={() => (showForm = true)} actionLabel="Create key" /></div>
  {:else}
    <section class="keys-card">
      <div class="table-heading">
        <div><strong>Issued keys</strong><span>Saved secrets are masked and cannot be copied as credentials. Attempts count upstream rows, so a turn that failed over across connections counts once per connection.</span></div>
        <div class="masked-badge"><LockKeyhole size={13} /> Masked list</div>
      </div>
      <div class="table-scroll">
        <table>
          <thead><tr><th>Name</th><th>Key fingerprint</th><th>Model access</th><th>Attempts</th><th>Last used</th><th>Created</th><th><span class="sr-only">Actions</span></th></tr></thead>
          <tbody>
            {#each keys as k}
              <tr>
                <td><strong>{k.name || 'Unnamed'}</strong></td>
                <td>
                  <code class="masked-key">{maskedKeyLabel(k)}</code>
                  <span class="masked-note">Not a usable credential</span>
                </td>
                <td>
                  {#if Array.isArray(k.allowed_models) && k.allowed_models.length}
                    <div class="chips compact">
                      {#each k.allowed_models.slice(0, 3) as model}
                        <span class="chip">{model}</span>
                      {/each}
                      {#if k.allowed_models.length > 3}
                        <span class="chip more">+{k.allowed_models.length - 3}</span>
                      {/if}
                    </div>
                  {:else}
                    <span class="all-models">All models</span>
                  {/if}
                </td>
                <td class="traffic">
                  {#if (k.usage?.requests || 0) > 0}
                    <strong>{(k.usage.requests).toLocaleString()}</strong>
                    <span class="traffic-detail">
                      {((k.usage.input_tokens || 0) + (k.usage.output_tokens || 0)).toLocaleString()} tokens{#if k.usage.errors} · {k.usage.errors} error{/if}
                    </span>
                  {:else}
                    <span class="traffic-idle">no traffic yet</span>
                  {/if}
                </td>
                <td class="created-date">{lastUsedLabel(k.usage)}</td>
                <td class="created-date">{k.created_at ? new Date(k.created_at).toLocaleDateString() : '-'}</td>
                <td class="actions">
                  <button class="edit-button" onclick={() => openPolicy(k)} title="Edit model access" aria-label={`Edit model access for ${k.name || 'unnamed'} key`}><SlidersHorizontal size={15} /></button>
                  <button class="delete-button" onclick={() => deleteKey(k.id)} title="Delete key" aria-label={`Delete ${k.name || 'unnamed'} key`}><Trash2 size={15} /></button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </section>
  {/if}
</div>

{#if policyKey}
  <div class="dialog-backdrop">
    <div class="policy-dialog" role="dialog" aria-modal="true" aria-labelledby="policy-title" aria-describedby="policy-note">
      <div class="policy-head">
        <div class="policy-icon"><SlidersHorizontal size={20} /></div>
        <div>
          <div class="eyebrow">Model access</div>
          <h2 id="policy-title">{policyKey.name || 'Unnamed key'}</h2>
        </div>
        <button class="icon-close" onclick={closePolicy} aria-label="Close"><X size={17} /></button>
      </div>
      <p id="policy-note" class="policy-note">
        Requests for any model outside this list are rejected with <code>403 permission_error</code> before reaching a provider.
        Leave the list empty to permit every model. Prefixes ending in <code>*</code> match by prefix, e.g. <code>gpt-4*</code>.
      </p>
      <ModelAccessPicker
        models={catalogue}
        aliases={aliasNames}
        selected={policyModels}
        loading={catalogLoading}
        onchange={(next) => (policyModels = next)}
      />
      <div class="policy-actions">
        <button class="btn-secondary" onclick={closePolicy} disabled={savingPolicy}>Cancel</button>
        <button class="btn-primary" onclick={savePolicy} disabled={savingPolicy}>{savingPolicy ? 'Saving…' : 'Save access'}</button>
      </div>
    </div>
  </div>
{/if}

{#if oneTimeSecret}
  <div class="dialog-backdrop">
    <div class="secret-dialog" role="dialog" aria-modal="true" aria-labelledby="secret-title" aria-describedby="secret-warning">
      <div class="warning-icon"><ShieldAlert size={27} /></div>
      <div class="eyebrow warning">One-time secret</div>
      <h2 id="secret-title">Save “{oneTimeSecret.name}” now</h2>
      <p id="secret-warning">This full API key is shown once and cannot be retrieved again after you close this dialog.</p>
      <div class="secret-value">
        <code>{oneTimeSecret.value}</code>
        <button class="copy-button" onclick={copyCurrentSecret}>
          {#if secretCopied}<Check size={16} /> Copied{:else}<Copy size={16} /> Copy full key{/if}
        </button>
      </div>
      {#if secretCopied}<div class="copy-confirmation" role="status"><Check size={14} /> Full key copied to clipboard.</div>{/if}
      <label class="acknowledgement">
        <input type="checkbox" bind:checked={secretAcknowledged} />
        <span>I saved this key and understand it cannot be retrieved again.</span>
      </label>
      <button class="btn-primary close-secret" onclick={dismissSecret} disabled={!secretAcknowledged}>Close and continue</button>
    </div>
  </div>
{/if}

<style>
  .keys-page { max-width: 1080px; margin: 0 auto; animation: fadeInUp .4s ease-out; }
  .hero-card { display: flex; align-items: center; gap: 16px; padding: 24px; border-radius: 18px; margin-bottom: 14px; background: linear-gradient(135deg, var(--color-primary-light), var(--color-purple-light)); border: 1px solid color-mix(in srgb, var(--color-primary) 22%, var(--color-border)); }
  .hero-icon { display: grid; place-items: center; width: 46px; height: 46px; flex: none; border-radius: 14px; color: var(--color-primary); background: var(--color-bg-card); box-shadow: var(--shadow-sm); }
  .eyebrow { color: var(--color-primary); text-transform: uppercase; letter-spacing: .09em; font-size: 10px; font-weight: 800; }
  h1, h2 { color: var(--color-fg-0); letter-spacing: -.025em; }
  h1 { margin: 2px 0 3px; font-size: 25px; }
  h2 { margin: 5px 0 7px; font-size: 23px; }
  .hero-card p, .secret-dialog p { margin: 0; color: var(--color-fg-2); font-size: 13px; }
  .create-button { margin-left: auto; flex: none; display: inline-flex; align-items: center; gap: 7px; }
  .summary-grid { display: grid; grid-template-columns: repeat(4, 1fr); gap: 10px; margin-bottom: 16px; }
  .summary-card { padding: 14px 16px; border-radius: 12px; border: 1px solid var(--color-border); background: var(--color-bg-card); }
  .summary-card span { display: block; color: var(--color-fg-3); font-size: 10px; font-weight: 700; text-transform: uppercase; letter-spacing: .07em; }
  .summary-card strong { display: block; margin-top: 4px; color: var(--color-fg-0); font: 700 20px var(--font-mono); }
  .summary-card.active { background: var(--color-success-light); border-color: color-mix(in srgb, var(--color-success) 22%, var(--color-border)); }
  .summary-card.security { background: var(--color-primary-light); border-color: color-mix(in srgb, var(--color-primary) 20%, var(--color-border)); }
  .summary-card.security strong { font-size: 16px; }
  .create-card { display: grid; grid-template-columns: 1fr; gap: 14px; padding: 18px; margin-bottom: 16px; border-radius: 14px; background: var(--color-bg-card); border: 1px solid var(--color-border); box-shadow: var(--shadow-sm); animation: fadeInScale .25s ease-out; }
  .create-intro strong, .create-intro span { display: block; }
  .create-card span, .table-heading span { margin-top: 3px; color: var(--color-fg-3); font-size: 11px; }
  .chips { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 10px; }
  .chips.compact { margin-top: 0; gap: 4px; }
  .btn-secondary { padding: 8px 13px; border: 1px solid var(--color-border); border-radius: 8px; background: var(--color-bg-card); color: var(--color-fg-1); font-weight: 650; font-size: 12px; cursor: pointer; }
  .btn-secondary:hover:not(:disabled) { background: var(--color-bg-body); }
  .btn-secondary:disabled { opacity: .5; cursor: not-allowed; }
  /* ---- model access editor ---- */
  .model-access { padding-top: 13px; border-top: 1px dashed var(--color-border); }
  .model-access-head strong { display: block; color: var(--color-fg-0); font-size: 12px; }
  .model-access-head span { display: block; margin-top: 3px; color: var(--color-fg-3); font-size: 11px; }
  .chip { display: inline-flex; align-items: center; gap: 4px; max-width: 100%; padding: 4px 7px; border-radius: 7px; color: var(--color-primary); background: var(--color-primary-light); border: 1px solid color-mix(in srgb, var(--color-primary) 20%, transparent); font: 600 11px var(--font-mono); overflow-wrap: anywhere; }
  .chip.more { color: var(--color-fg-2); background: var(--color-bg-body); border-color: var(--color-border); }
  .all-models { color: var(--color-fg-3); font-size: 11.5px; }
  .edit-button { display: inline-grid; place-items: center; padding: 7px; margin-right: 6px; border: 1px solid var(--color-border); border-radius: 8px; background: var(--color-bg-card); color: var(--color-fg-2); cursor: pointer; }
  .edit-button:hover { color: var(--color-primary); border-color: var(--color-primary); background: var(--color-primary-light); }
  .policy-dialog { width: min(620px, 100%); max-height: 88vh; overflow-y: auto; padding: 24px; border-radius: 20px; border: 1px solid var(--color-border); background: var(--color-bg-card); box-shadow: 0 24px 80px rgba(0,0,0,.35); animation: fadeInScale .25s ease-out; }
  .policy-head { display: flex; align-items: center; gap: 12px; }
  .policy-icon { display: grid; place-items: center; width: 42px; height: 42px; flex: none; border-radius: 12px; color: var(--color-primary); background: var(--color-primary-light); }
  .policy-head h2 { margin: 2px 0 0; font-size: 20px; }
  .icon-close { margin-left: auto; display: inline-grid; place-items: center; padding: 7px; border: 1px solid var(--color-border); border-radius: 8px; background: var(--color-bg-card); color: var(--color-fg-2); cursor: pointer; }
  .icon-close:hover { color: var(--color-error); border-color: var(--color-error); }
  .policy-note code { padding: 1px 4px; border-radius: 4px; background: var(--color-bg-body); font-size: 10.5px; }
  .policy-note { margin: 14px 0 0; color: var(--color-fg-2); font-size: 12px; line-height: 1.5; }
  .policy-actions { display: flex; justify-content: flex-end; gap: 9px; margin-top: 18px; padding-top: 15px; border-top: 1px solid var(--color-border); }
  .create-controls { display: flex; gap: 9px; }
  .create-controls input { flex: 1; min-width: 0; }
  .keys-card { border-radius: 15px; overflow: hidden; border: 1px solid var(--color-border); background: var(--color-bg-card); box-shadow: var(--shadow-sm); }
  .table-heading { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 15px 17px; border-bottom: 1px solid var(--color-border); }
  .table-heading strong, .table-heading span { display: block; }
  .masked-badge { display: inline-flex; align-items: center; gap: 5px; flex: none; padding: 6px 9px; color: var(--color-primary); background: var(--color-primary-light); border-radius: 8px; font-size: 11px; font-weight: 700; }
  .table-scroll { overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th { text-align: left; padding: 11px 16px; font-size: 10px; font-weight: 700; text-transform: uppercase; letter-spacing: .06em; color: var(--color-fg-3); background: var(--color-bg-body); border-bottom: 1px solid var(--color-border); }
  td { padding: 13px 16px; border-bottom: 1px solid var(--color-border-light); color: var(--color-fg-1); }
  tbody tr:last-child td { border-bottom: 0; }
  .masked-key { display: inline-block; padding: 4px 8px; border-radius: 6px; background: var(--color-bg-body); color: var(--color-fg-2); font-size: 11px; }
  .masked-note { display: block; margin-top: 4px; color: var(--color-fg-3); font-size: 10px; }
  .created-date { color: var(--color-fg-3); font-size: 12px; }
  /* Traffic cell: the request count is the headline, tokens/errors are context.
     An idle key says "no traffic" explicitly — an empty cell would read as a
     failed lookup rather than a key nobody has used. */
  .traffic strong { display: block; font: 600 13px var(--font-mono); color: var(--color-fg-0); }
  .traffic .traffic-detail { display: block; font-size: 11px; color: var(--color-fg-3); }
  .traffic .traffic-idle { font-size: 12px; color: var(--color-fg-3); font-style: italic; }
  .actions { text-align: right; }
  .delete-button { display: inline-grid; place-items: center; padding: 7px; border: 1px solid var(--color-border); border-radius: 8px; background: var(--color-bg-card); color: var(--color-error); cursor: pointer; }
  .delete-button:hover { background: var(--color-error-light); }
  .dialog-backdrop { position: fixed; inset: 0; z-index: 1000; display: grid; place-items: center; padding: 18px; background: rgba(8, 15, 30, .68); backdrop-filter: blur(5px); animation: fadeIn .2s ease-out; }
  .secret-dialog { width: min(610px, 100%); padding: 27px; border-radius: 20px; border: 1px solid color-mix(in srgb, var(--color-warning) 36%, var(--color-border)); background: var(--color-bg-card); box-shadow: 0 24px 80px rgba(0,0,0,.35); animation: fadeInScale .25s ease-out; }
  .warning-icon { display: grid; place-items: center; width: 52px; height: 52px; margin-bottom: 13px; border-radius: 15px; color: var(--color-warning); background: var(--color-warning-light); }
  .eyebrow.warning { color: var(--color-warning); }
  .secret-value { margin-top: 18px; padding: 13px; border: 1px solid color-mix(in srgb, var(--color-warning) 32%, var(--color-border)); border-radius: 12px; background: var(--color-warning-light); }
  .secret-value code { display: block; padding: 10px; overflow-wrap: anywhere; color: var(--color-fg-0); background: var(--color-bg-card); border-radius: 8px; font-size: 12px; user-select: all; }
  .copy-button { width: 100%; display: inline-flex; align-items: center; justify-content: center; gap: 7px; margin-top: 9px; padding: 10px; border: 0; border-radius: 8px; color: white; background: var(--color-primary); font-weight: 700; cursor: pointer; }
  .copy-confirmation { display: flex; align-items: center; gap: 6px; margin-top: 9px; color: var(--color-success); font-size: 12px; font-weight: 650; }
  .acknowledgement { display: flex; align-items: flex-start; gap: 9px; margin: 17px 0 13px; padding: 12px; border-radius: 10px; color: var(--color-fg-1); background: var(--color-bg-body); font-size: 12px; cursor: pointer; }
  .acknowledgement input { margin-top: 2px; accent-color: var(--color-primary); }
  .close-secret { width: 100%; }
  @media (max-width: 640px) {
    .hero-card { align-items: flex-start; flex-wrap: wrap; padding: 19px; }
    .create-button { width: 100%; margin-left: 0; }
    .summary-grid { grid-template-columns: 1fr 1fr; }
    .summary-card.security { grid-column: 1 / -1; }
    .create-card { grid-template-columns: 1fr; }
    .create-controls { flex-direction: column; }
    .policy-dialog { padding: 19px; }
    .table-heading { align-items: flex-start; }
    .secret-dialog { padding: 21px; }
  }
</style>
