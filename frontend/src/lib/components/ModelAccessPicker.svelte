<script lang="ts" module>
  export type PickerModel = { id: string; sources: string[]; count: number; kind?: 'model' | 'route' };
</script>

<script lang="ts">
  import { tick } from 'svelte';
  import { ChevronDown, Plus, Search, TriangleAlert, X } from 'lucide-svelte/icons';

  let {
    models = [],
    aliases = [],
    selected = [],
    loading = false,
    onchange
  } = $props<{
    models?: PickerModel[];
    aliases?: string[];
    selected?: string[];
    loading?: boolean;
    onchange: (next: string[]) => void;
  }>();

  let open = $state(false);
  let query = $state('');
  let activeIndex = $state(0);
  let searchInput = $state<HTMLInputElement>();
  const LIST_LIMIT = 60;

  const catalogue = $derived.by(() => {
    const rows: PickerModel[] = [
      ...aliases.map((a: string) => ({ id: a, sources: ['alias'], count: 0, kind: 'route' as const })),
      ...models
    ];
    return rows.sort((a, b) => (a.kind === 'route' ? 0 : 1) - (b.kind === 'route' ? 0 : 1) || a.id.localeCompare(b.id));
  });

  const known = $derived(new Set(catalogue.map(m => m.id.toLowerCase())));

  // An entry is "unknown" when the gateway has never discovered that exact id and
  // it is not a prefix pattern. Typing `cor` instead of `core` used to be stored
  // silently and produced a key that could call nothing.
  function firstUnmatched(pattern: string): string {
    if (!pattern || pattern.includes('*')) return '';
    return known.has(pattern.toLowerCase()) ? '' : pattern;
  }
  const unmatched = $derived(selected.filter((p: string) => firstUnmatched(p) !== ''));

  const filtered = $derived.by(() => {
    const q = query.trim().toLowerCase();
    const chosen = new Set(selected.map((s: string) => s.toLowerCase()));
    let pool = catalogue.filter(m => !chosen.has(m.id.toLowerCase()));
    if (q) {
      pool = pool.filter(m =>
        m.id.toLowerCase().includes(q) || m.sources.some((s: string) => s.toLowerCase().includes(q))
      );
    }
    return pool.slice(0, LIST_LIMIT);
  });
  const more = $derived(filtered.length === LIST_LIMIT && catalogue.length > LIST_LIMIT);

  function commit(next: string[]) {
    const seen = new Set<string>();
    const dedup: string[] = [];
    for (const item of next) {
      const v = item.trim();
      if (!v) continue;
      const key = v.toLowerCase();
      if (seen.has(key)) continue;
      seen.add(key);
      dedup.push(v);
    }
    onchange(dedup);
  }

  function add(id: string) {
    if (!id.trim()) return;
    commit([...selected, id]);
    query = '';
    activeIndex = 0;
  }
  function remove(id: string) {
    commit(selected.filter((s: string) => s !== id));
  }
  function onSearchKeydown(e: KeyboardEvent) {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      activeIndex = Math.min(activeIndex + 1, Math.max(filtered.length - 1, 0));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      activeIndex = Math.max(activeIndex - 1, 0);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      const hit = filtered[activeIndex];
      if (hit) add(hit.id);
      else if (query.trim()) add(query.trim());
    } else if (e.key === 'Backspace' && !query && selected.length) {
      remove(selected[selected.length - 1]);
    }
  }

  async function toggle() {
    open = !open;
    if (open) {
      await tick();
      searchInput?.focus();
    }
  }
</script>

<div class="picker">
  {#if selected.length}
    <div class="chips">
      {#each selected as pattern}
        {@const missing = firstUnmatched(pattern) !== ''}
        <span class="chip" class:missing>
          <code>{pattern}</code>
          {#if missing}<TriangleAlert size={11} aria-hidden="true" />{/if}
          <button type="button" class="chip-x" onclick={() => remove(pattern)} aria-label={`Remove ${pattern}`}><X size={11} /></button>
        </span>
      {/each}
    </div>
  {:else}
    <p class="empty-note">No restriction — this key may call every model.</p>
  {/if}

  {#if unmatched.length}
    <div class="warn" role="status">
      <TriangleAlert size={14} />
      <div>
        <strong>Not found in this gateway</strong>
        <span>{unmatched.join(', ')} — no connection serves {unmatched.length === 1 ? 'this id' : 'these ids'}. Requests using {unmatched.length === 1 ? 'it' : 'them'} will be rejected.</span>
      </div>
    </div>
  {/if}

  <button type="button" class="trigger" aria-expanded={open} onclick={toggle}>
    <span class="trigger-copy">
      {#if loading}Loading model list…
      {:else if open}Pick from {catalogue.length} models and routes
      {:else}<Plus size={13} /> Add model or route{/if}
    </span>
    <span class="chev" class:rotated={open}><ChevronDown size={15} /></span>
  </button>

  {#if open}
    <div class="panel">
      <label class="search">
        <Search size={14} />
        <span class="sr-only">Search models</span>
        <input
          bind:this={searchInput}
          bind:value={query}
          onkeydown={onSearchKeydown}
          oninput={() => (activeIndex = 0)}
          placeholder="Search by model id, provider or account…"
          autocomplete="off"
          role="combobox"
          aria-expanded="true"
          aria-controls="model-access-options"
        />
        {#if query}<button type="button" class="clear" onclick={() => (query = '')} aria-label="Clear search"><X size={13} /></button>{/if}
      </label>

      <div class="options" id="model-access-options" role="listbox" aria-label="Available models">
        {#each filtered as model, i}
          <button
            type="button"
            role="option"
            aria-selected="false"
            class:active={i === activeIndex}
            onclick={() => add(model.id)}
            onmouseenter={() => (activeIndex = i)}
          >
            <span class="id-row">
              <code>{model.id}</code>
              {#if model.kind === 'route'}<span class="badge route">route</span>{/if}
            </span>
            <small>
              {#if model.kind === 'route'}alias / combo
              {:else}{model.sources.slice(0, 2).join(' · ')}{#if model.count > 2} +{model.count - 2}{/if}{/if}
            </small>
          </button>
        {/each}
        {#if filtered.length === 0}
          <div class="no-hit">
            <p>No model matches “{query}”.</p>
            {#if query.trim()}
              <button type="button" class="btn-ghost" onclick={() => add(query.trim())}>
                Add “{query.trim()}” anyway
              </button>
            {/if}
          </div>
        {/if}
      </div>
      {#if more}<p class="more">Showing first {LIST_LIMIT} — type to narrow.</p>{/if}
      <p class="tip">Prefixes ending in <code>*</code> are allowed, e.g. <code>claude-*</code>.</p>
    </div>
  {/if}
</div>

<style>
  .picker { position: relative; }
  .chips { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 8px; }
  .chip { display: inline-flex; align-items: center; gap: 4px; max-width: 100%; padding: 4px 6px 4px 8px; border-radius: 7px; color: var(--color-primary); background: var(--color-primary-light); border: 1px solid color-mix(in srgb, var(--color-primary) 20%, transparent); font: 600 11px var(--font-mono); }
  .chip.missing { color: var(--color-warning); background: var(--color-warning-light); border-color: color-mix(in srgb, var(--color-warning) 40%, transparent); }
  .chip code { background: none; padding: 0; font: inherit; overflow-wrap: anywhere; }
  .chip-x { display: inline-grid; place-items: center; padding: 0; border: 0; background: none; color: inherit; opacity: .65; cursor: pointer; }
  .chip-x:hover { opacity: 1; color: var(--color-error); }
  .warn { display: flex; gap: 8px; margin-bottom: 9px; padding: 9px 11px; border-radius: 9px; color: var(--color-warning); background: var(--color-warning-light); border: 1px solid color-mix(in srgb, var(--color-warning) 32%, transparent); font-size: 11.5px; }
  .warn strong { display: block; margin-bottom: 2px; }
  .warn span { color: var(--color-fg-2); }
  .empty-note { margin: 0 0 8px; color: var(--color-fg-3); font-size: 11.5px; }
  .trigger { width: 100%; display: flex; align-items: center; justify-content: space-between; gap: 8px; padding: 8px 10px; border: 1px dashed var(--color-border); border-radius: 8px; background: var(--color-bg-card); color: var(--color-fg-2); font-size: 12px; cursor: pointer; }
  .trigger:hover { border-color: var(--color-primary); color: var(--color-primary); }
  .trigger-copy { display: inline-flex; align-items: center; gap: 6px; }
  .chev { display: grid; place-items: center; transition: transform .15s ease; }
  .chev.rotated { transform: rotate(180deg); }
  .panel { margin-top: 6px; border: 1px solid var(--color-border); border-radius: 10px; background: var(--color-bg-card); box-shadow: var(--shadow-sm); overflow: hidden; }
  .search { display: flex; align-items: center; gap: 8px; padding: 9px 11px; border-bottom: 1px solid var(--color-border); }
  .search input { flex: 1; min-width: 0; border: 0; outline: 0; background: transparent; color: var(--color-fg-0); font-size: 12px; }
  .clear { display: inline-grid; place-items: center; padding: 2px; border: 0; background: none; color: var(--color-fg-3); cursor: pointer; }
  .options { max-height: 268px; overflow-y: auto; padding: 5px; }
  .options button { width: 100%; display: block; padding: 7px 9px; border: 0; border-radius: 7px; background: transparent; color: var(--color-fg-1); text-align: left; cursor: pointer; }
  .options button:hover, .options button.active { background: var(--color-primary-light); }
  .id-row { display: flex; align-items: center; gap: 6px; }
  .id-row code { font: 12px var(--font-mono); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .options small { display: block; margin-top: 1px; color: var(--color-fg-3); font-size: 10px; }
  .badge { padding: 1px 5px; border-radius: 4px; font-size: 9px; font-weight: 800; text-transform: uppercase; letter-spacing: .04em; }
  .badge.route { color: var(--color-primary); background: var(--color-primary-light); }
  .no-hit { padding: 16px; text-align: center; font-size: 11.5px; color: var(--color-fg-3); }
  .no-hit p { margin: 0 0 8px; }
  .btn-ghost { padding: 6px 10px; border: 1px solid var(--color-border); border-radius: 7px; background: var(--color-bg-card); color: var(--color-fg-1); font-size: 11.5px; cursor: pointer; }
  .btn-ghost:hover { border-color: var(--color-primary); color: var(--color-primary); }
  .more, .tip { margin: 0; padding: 7px 11px; color: var(--color-fg-3); font-size: 10.5px; border-top: 1px solid var(--color-border-light); }
  .tip code { padding: 1px 3px; border-radius: 3px; background: var(--color-bg-body); }
  .sr-only { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0, 0, 0, 0); }
</style>
