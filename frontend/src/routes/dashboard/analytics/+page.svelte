<script lang="ts">
  import TabNav from '$lib/components/TabNav.svelte';
  const __tabs = [
    { label: 'Requests', path: '/dashboard/analytics' },
    { label: 'Usage', path: '/dashboard/usage' },
    { label: 'Quota Tracker', path: '/dashboard/quota' },
    { label: 'Savings', path: '/dashboard/savings' },
    { label: 'Logs', path: '/dashboard/logs' },
    { label: 'Metrics', path: '/dashboard/observability' }
  ];
  import { onMount, onDestroy } from 'svelte';
  import { api } from '$lib/api';
  import Spinner from '$lib/components/Spinner.svelte';
  import EmptyState from '$lib/components/EmptyState.svelte';
  import { TrendingUp, Zap, Database, Clock, Activity, Server, Cpu, AlertCircle } from 'lucide-svelte/icons';
  import { analyticsScope } from '$lib/workflow-consolidation';

  interface LogEntry {
    id: string;
    model: string;
    provider: string;
    status: number;
    input_tokens: number;
    output_tokens: number;
    latency_ms: number;
    cached: number;
    created_at: string;
  }

  interface Stats {
    total_requests: number;
    cache_hit_rate: number;
    avg_latency: number;
    active_connections: number;
  }

  let stats = $state<Stats | null>(null);
  let logs = $state<LogEntry[]>([]);
  let loading = $state(true);
  let error = $state('');
  let statsError = $state('');
  let logsError = $state('');
  let logsAvailable = $state(false);
  let sseAbort: AbortController | null = null;
  let sseConnected = $state(false);
  let lastSseUpdate = $state<string | null>(null);
  let retrievedAt = $state<Date | null>(null);

  const COLORS = ['#3c50e0', '#10b981', '#f59e0b', '#8b5cf6', '#ec4899', '#06b6d4', '#84cc16', '#f97316'];

  async function loadAnalytics() {
    loading = true;
    error = '';
    statsError = '';
    logsError = '';
    try {
      const [statsResult, logsResult] = await Promise.allSettled([
        api.get<any>('/api/dashboard/stats'),
        api.get<{ data: LogEntry[] }>('/api/logs')
      ]);
      stats = statsResult.status === 'fulfilled' ? (statsResult.value?.data || statsResult.value || null) : null;
      logs = logsResult.status === 'fulfilled' ? (logsResult.value?.data || []) : [];
      logsAvailable = logsResult.status === 'fulfilled';
      if (statsResult.status === 'rejected') statsError = statsResult.reason?.message || 'unavailable';
      if (logsResult.status === 'rejected') logsError = logsResult.reason?.message || 'unavailable';
      if (statsResult.status === 'rejected' && logsResult.status === 'rejected') {
        error = `Dashboard stats: ${statsError}. Request logs: ${logsError}.`;
      }
      retrievedAt = new Date();
    } catch (e: any) {
      error = e.message || 'Failed to load analytics data';
    }
    loading = false;
  }

  async function connectStatsStream() {
    if (typeof window === 'undefined') return;
    sseAbort?.abort();
    const ctrl = new AbortController();
    sseAbort = ctrl;
    try {
      // Use api.raw() so Authorization: Bearer is sent (native EventSource cannot send headers).
      const res = await api.raw('/api/analytics/stream', {
        headers: { Accept: 'text/event-stream' },
        signal: ctrl.signal
      });
      if (!res || !res.ok || !res.body) {
        sseConnected = false;
        return;
      }
      sseConnected = true;
      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        const events = buffer.split(/\r?\n\r?\n/);
        buffer = events.pop() ?? '';
        for (const evt of events) {
          const dataLines = evt
            .split(/\r?\n/)
            .filter((line) => line.startsWith('data:'))
            .map((line) => line.slice(5).trim());
          if (!dataLines.length) continue;
          try {
            const data = JSON.parse(dataLines.join('\n'));
            if (data && stats) {
              if (data.total_requests != null) stats.total_requests = data.total_requests;
              if (data.avg_latency != null) stats.avg_latency = data.avg_latency;
              if (data.cached_hits != null && stats.total_requests > 0) {
                stats.cache_hit_rate = Math.round((data.cached_hits / stats.total_requests) * 100);
              }
              lastSseUpdate = new Date().toLocaleTimeString();
            }
          } catch {}
        }
      }
      sseConnected = false;
    } catch {
      sseConnected = false;
    }
  }

  onMount(() => {
    loadAnalytics();
    connectStatsStream();
  });

  onDestroy(() => {
    sseAbort?.abort();
    sseAbort = null;
  });

  let providerBreakdown = $derived.by(() => {
    const map = new Map<string, { requests: number; tokens: number; totalLatency: number }>();
    for (const log of logs) {
      const p = log.provider || 'Unknown';
      const entry = map.get(p) || { requests: 0, tokens: 0, totalLatency: 0 };
      entry.requests++;
      entry.tokens += (log.input_tokens || 0) + (log.output_tokens || 0);
      entry.totalLatency += log.latency_ms || 0;
      map.set(p, entry);
    }
    return Array.from(map.entries()).map(([name, d]) => ({
      name,
      requests: d.requests,
      tokens: d.tokens,
      avgLatency: d.requests > 0 ? Math.round(d.totalLatency / d.requests) : 0
    })).sort((a, b) => b.requests - a.requests);
  });

  let modelBreakdown = $derived.by(() => {
    const map = new Map<string, { requests: number; inputTokens: number; outputTokens: number }>();
    for (const log of logs) {
      const m = log.model || 'Unknown';
      const entry = map.get(m) || { requests: 0, inputTokens: 0, outputTokens: 0 };
      entry.requests++;
      entry.inputTokens += log.input_tokens || 0;
      entry.outputTokens += log.output_tokens || 0;
      map.set(m, entry);
    }
    return Array.from(map.entries()).map(([name, d]) => ({
      name, ...d
    })).sort((a, b) => b.requests - a.requests);
  });

  let statusBreakdown = $derived.by(() => {
    let success = 0, errors = 0, cached = 0;
    for (const log of logs) {
      if (log.cached) cached++;
      else if (log.status >= 200 && log.status < 300) success++;
      else errors++;
    }
    return { success, errors, cached, total: logs.length };
  });

  let totalTokens = $derived(logs.reduce((s, l) => s + (l.input_tokens || 0) + (l.output_tokens || 0), 0));
  let scope = $derived(stats && logsAvailable ? analyticsScope(stats.total_requests, logs.length) : null);
  let statsScopeLabel = $derived(stats ? 'All recorded requests' : 'All-recorded statistics unavailable');
  let retainedScopeLabel = $derived(logsAvailable ? `${logs.length} retained request rows` : 'Retained request rows unavailable');

  function formatLatency(ms: number): string {
    if (ms >= 1000) return (ms / 1000).toFixed(1) + 's';
    return Math.round(ms) + 'ms';
  }
</script>

<TabNav tabs={__tabs} />


<div style="animation: fadeInUp 0.4s ease-out;">
  <div class="flex items-center justify-between" style="margin-bottom: 20px;">
    <h2 style="font-size: 18px; font-weight: 600; color: var(--color-fg-0); margin: 0;">Analytics</h2>
    <div class="flex items-center gap-2">
      <div class="live-stream-badge" class:connected={sseConnected} title={sseConnected ? `SSE transport connected${lastSseUpdate ? `; latest counter event ${lastSseUpdate}` : '; waiting for a counter event'}` : 'SSE transport disconnected'}>
        <span class="live-pulse-dot" class:active={sseConnected}></span>
        <span>{sseConnected ? 'Counter stream connected' : 'Counter stream offline'}</span>
      </div>
      <button class="btn-secondary flex items-center gap-1.5" style="padding: 5px 12px; font-size: 12px;" onclick={loadAnalytics} title="Reload analytics">
        <Clock size={13} />
        <span>Reload</span>
      </button>
    </div>
  </div>

  {#if loading}
    <Spinner />
  {:else if error}
    <div class="card"><EmptyState icon={AlertCircle} title="Failed to load analytics" description={error} action={loadAnalytics} actionLabel="Retry" /></div>
  {:else if logs.length === 0 && !stats && !statsError && !logsError}
    <div class="card"><EmptyState icon={TrendingUp} title="No analytics data" description="Analytics will appear once traffic flows through the gateway." /></div>
  {:else}
    <!-- Metric cards -->
    {#if statsError || logsError}
      <div class="scope-note">
        <strong>Partial data:</strong>
        {#if statsError}Dashboard stats unavailable: {statsError}.{/if}
        {#if logsError}Request logs unavailable: {logsError}.{/if}
        Metrics below use only the available source and do not claim reconciliation.
      </div>
    {/if}
    <div class="scope-note" class:reconciled={scope?.reconciled === true}>
      <strong>Scope:</strong>
      {#if stats && logsAvailable}
        Total Requests is the gateway’s all-recorded counter. Breakdowns below use {scope!.snapshotLabel} returned by <code>/api/logs</code>. {scope!.note}
      {:else if stats}
        Gateway counters use all recorded requests. Retained-row metrics are unavailable because <code>/api/logs</code> was not collected.
      {:else}
        Metrics use {retainedScopeLabel} returned by <code>/api/logs</code>. The all-recorded counter is unavailable.
      {/if}
      {#if retrievedAt}<span> Retrieved {retrievedAt.toLocaleTimeString()}.</span>{/if}
    </div>
    <div class="grid gap-4" style="grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); margin-bottom: 24px;">
      {#each [
        { icon: Activity, label: 'Total Requests', value: stats ? stats.total_requests.toLocaleString() : '—', scope: statsScopeLabel, color: 'var(--color-primary)' },
        { icon: Database, label: 'Total Tokens', value: logsAvailable ? totalTokens.toLocaleString() : '—', scope: retainedScopeLabel, color: 'var(--color-success)' },
        { icon: Zap, label: 'Cache Hit Rate', value: stats ? stats.cache_hit_rate + '%' : '—', scope: statsScopeLabel, color: 'var(--color-info)' },
        { icon: Clock, label: 'Avg Latency', value: stats ? formatLatency(stats.avg_latency) : '—', scope: statsScopeLabel, color: 'var(--color-warning)' }
      ] as m}
        <div class="card" style="padding: 18px; position: relative; overflow: hidden;">
          <div style="position: absolute; top: 0; left: 0; right: 0; height: 3px; background: {m.color};"></div>
          <m.icon size={20} style="color: {m.color}; margin-bottom: 8px;" stroke-width={1.8} />
          <div style="font-size: 20px; font-weight: 700; font-family: var(--font-mono); color: var(--color-fg-0); letter-spacing: -0.3px;">{m.value}</div>
          <div style="font-size: 12px; font-weight: 500; color: var(--color-fg-3); margin-top: 2px;">{m.label}</div>
          <div class="metric-scope">{m.scope}</div>
        </div>
      {/each}
    </div>

    <!-- Status breakdown -->
    <div class="card" style="margin-bottom: 24px;">
      <div style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin-bottom: 16px;">Request Status Breakdown</div>
      <div class="grid gap-3" style="grid-template-columns: repeat(auto-fit, minmax(120px, 1fr));">
        {#each [
          { label: 'Success', value: statusBreakdown.success, color: 'var(--color-success)' },
          { label: 'Errors', value: statusBreakdown.errors, color: 'var(--color-error)' },
          { label: 'Cached', value: statusBreakdown.cached, color: 'var(--color-info)' },
          { label: 'Total', value: statusBreakdown.total, color: 'var(--color-primary)' }
        ] as item}
          {@const total = statusBreakdown.total || 1}
          <div>
            <div class="flex items-center justify-between" style="margin-bottom: 6px;">
              <span style="font-size: 12px; font-weight: 500; color: var(--color-fg-2);">{item.label}</span>
              <span style="font-size: 13px; font-weight: 700; font-family: var(--font-mono); color: var(--color-fg-0);">{item.value}</span>
            </div>
            <div style="height: 6px; background: var(--color-border); border-radius: 3px; overflow: hidden;">
              <div style="height: 100%; width: {(item.value / total) * 100}%; background: {item.color}; border-radius: 3px; transition: width 0.4s ease;"></div>
            </div>
          </div>
        {/each}
      </div>
    </div>

    <!-- Provider breakdown -->
    {#if providerBreakdown.length > 0}
      <div class="card" style="margin-bottom: 24px;">
        <div style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin-bottom: 16px;">
          <Server size={16} style="display: inline; vertical-align: -3px; margin-right: 6px; color: var(--color-primary);" />
          Requests by Provider
        </div>
        <div style="overflow-x: auto;">
          <table style="width: 100%; border-collapse: collapse; font-size: 13px;">
            <thead>
              <tr>
                {#each ['Provider', 'Requests', 'Tokens', 'Avg Latency'] as h}
                  <th style="text-align: left; padding: 10px 14px; font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: 0.5px; color: var(--color-fg-3); border-bottom: 1px solid var(--color-border); background: var(--color-bg-body);">{h}</th>
                {/each}
              </tr>
            </thead>
            <tbody>
              {#each providerBreakdown as p, i}
                <tr style="border-bottom: 1px solid var(--color-border-light);">
                  <td style="padding: 10px 14px;">
                    <div class="flex items-center gap-2">
                      <span class="w-2 h-2 rounded-full" style="background: {COLORS[i % COLORS.length]};"></span>
                      <span style="font-weight: 500; color: var(--color-fg-0);">{p.name}</span>
                    </div>
                  </td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{p.requests.toLocaleString()}</td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{p.tokens.toLocaleString()}</td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{formatLatency(p.avgLatency)}</td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>
    {/if}

    <!-- Model breakdown -->
    {#if modelBreakdown.length > 0}
      <div class="card">
        <div style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin-bottom: 16px;">
          <Cpu size={16} style="display: inline; vertical-align: -3px; margin-right: 6px; color: var(--color-purple);" />
          Requests by Model
        </div>
        <div style="overflow-x: auto;">
          <table style="width: 100%; border-collapse: collapse; font-size: 13px;">
            <thead>
              <tr>
                {#each ['Model', 'Requests', 'Tokens In', 'Tokens Out'] as h}
                  <th style="text-align: left; padding: 10px 14px; font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: 0.5px; color: var(--color-fg-3); border-bottom: 1px solid var(--color-border); background: var(--color-bg-body);">{h}</th>
                {/each}
              </tr>
            </thead>
            <tbody>
              {#each modelBreakdown as m, i}
                <tr style="border-bottom: 1px solid var(--color-border-light);">
                  <td style="padding: 10px 14px; font-weight: 500; color: var(--color-fg-0); font-size: 12px; font-family: var(--font-mono);">{m.name}</td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{m.requests.toLocaleString()}</td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{m.inputTokens.toLocaleString()}</td>
                  <td style="padding: 10px 14px; font-family: var(--font-mono); font-size: 12px;">{m.outputTokens.toLocaleString()}</td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>
    {/if}
  {/if}
</div>

<style>
  .scope-note { margin-bottom:14px; padding:10px 13px; border:1px solid color-mix(in srgb,var(--color-warning) 30%,transparent); background:color-mix(in srgb,var(--color-warning) 8%,var(--color-bg-card)); border-radius:9px; color:var(--color-fg-2); font-size:11px; line-height:1.5; }
  .scope-note.reconciled { border-color:color-mix(in srgb,var(--color-success) 30%,transparent); background:color-mix(in srgb,var(--color-success) 7%,var(--color-bg-card)); }
  .scope-note code { font-family:var(--font-mono); }
  .metric-scope { margin-top:6px; font-size:10px; color:var(--color-fg-3); }
  .live-stream-badge {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
    font-weight: 600;
    color: var(--color-fg-3);
    background: var(--color-bg-card);
    border: 1px solid var(--color-border);
    padding: 3px 9px;
    border-radius: 12px;
  }
  .live-stream-badge.connected {
    color: var(--color-success);
    border-color: rgba(34,197,94,0.3);
    background: rgba(34,197,94,0.06);
  }
  .live-pulse-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-fg-3);
  }
  .live-pulse-dot.active {
    background: var(--color-success);
    box-shadow: 0 0 8px rgba(34,197,94,0.8);
    animation: livePulse 2s infinite;
  }
  @keyframes livePulse {
    0%, 100% { opacity: 1; transform: scale(1); }
    50% { opacity: 0.4; transform: scale(1.15); }
  }
</style>
