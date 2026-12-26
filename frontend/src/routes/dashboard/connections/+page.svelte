<script lang="ts">
  import TabNav from '$lib/components/TabNav.svelte';
  const __tabs = [
    { label: 'Accounts', path: '/dashboard/connections' },
    { label: 'Discover Free', path: '/dashboard/discover' },
    { label: 'OAuth Providers', path: '/dashboard/oauth-ide' },
    { label: 'Muse', path: '/dashboard/muse' }
  ];
  import { onMount } from 'svelte';
  import { api } from '$lib/api';
  import { confirmAction } from '$lib/confirm';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import Spinner from '$lib/components/Spinner.svelte';
  import EmptyState from '$lib/components/EmptyState.svelte';
  import { showToast } from '$lib/toast';
  import { OAUTH_IDE_PRESETS, type OAuthIdePreset } from '$lib/oauthIdePresets';
  import { brandForProvider, logoPaths } from '$lib/oauthIdeBrands';
  import {
    wireState,
    wireStateLabel,
    type OAuthAccount,
    type OAuthAccountsResponse,
    type OAuthProviderAccounts
  } from '$lib/oauthAccounts';
  import { Link2, Plus, TestTube2, RefreshCw, Trash2, ToggleLeft, ToggleRight, X, Search, Check, Sparkles, Settings, Edit2, Pencil, Save, FolderTree, Eye, EyeOff, Copy, Box, Cpu, ShieldAlert, Layers, ChevronRight, ChevronDown, Zap, CheckCircle2, AlertCircle, TriangleAlert, FlaskConical } from 'lucide-svelte';

  let connections = $state<any[]>([]);
  let loading = $state(true);
  let error = $state('');
  let showForm = $state(false);

  let testing = $state<string | null>(null);

  // Balance/credit state
  let balances = $state<Record<string, any>>({});
  let balancesLoading = $state(false);
  let expandedBalance = $state<string | null>(null);
  let syncing = $state<string | null>(null);
  let presetSearch = $state('');

  // Curl import state
  let showCurlImport = $state(false);
  let curlText = $state('');
  let curlImporting = $state(false);
  let curlResult = $state<{success: boolean; id?: string; name?: string; base_url?: string; discovery?: any; error?: string} | null>(null);

  // Preset management state
  let presets = $state<any[]>([]);
  let presetsLoading = $state(true);
  let showManageModal = $state(false);
  let manageTab = $state<'presets' | 'categories'>('presets');
  let editingPreset = $state<any | null>(null);
  let showEditForm = $state(false);
  let presetForm = $state({ name: '', domain: '', base_url: '', format: 'openai', key_label: 'API Key', category: 'foundation' });
  let savingPreset = $state(false);

  // Category management state
  let categories = $state<any[]>([]);
  let categoriesLoading = $state(true);
  let editingCategory = $state<any | null>(null);
  let showCategoryForm = $state(false);
  let categoryForm = $state({ key: '', label: '', icon: '📦', color: '#8b5cf6', sort_order: 100 });
  let savingCategory = $state(false);

  // Models viewer state
  let viewingModelsOf = $state<any | null>(null); // connection being inspected
  let modelsList = $state<any[]>([]);
  let modelsLoading = $state(false);
  let modelsSearch = $state('');
  let modelSyncing = $state(false);
  let togglingModelId = $state<string | null>(null);
  // Per-model test state: model_id -> { status: 'testing' | 'ok' | ... , latency_ms, message }
  let modelTestState = $state<Record<string, any>>({});
  // Bulk test-all state
  let bulkModelTesting = $state(false);
  let bulkModelTestSummary = $state<string | null>(null);
  let bulkCancelRequested = $state(false);
  let bulkCurrentIndex = $state(0);
  let bulkTotalCount = $state(0);

  let oauthIdeEnabled = $state(false);
  let oauthSessions = $state<{ provider: string; status: string }[]>([]);
  let oauthAccountProviders = $state<OAuthProviderAccounts[]>([]);
  let oauthAccountRows = $state<OAuthAccount[]>([]);
  let wiringOAuth = $state('');
  let oauthExpanded = $state(false);
  let presetsExpanded = $state(false);
  let connectionsLoadedAt = $state<number | null>(null);

  // Connection search/filter state
  let searchQuery = $state('');
  let openMenuConnId = $state<string | null>(null);
  let addMenuOpen = $state(false);
  let bulkMode = $state(false);
  let selectedConnectionIds = $state<Set<string>>(new Set());
  let addMenuButton: HTMLButtonElement;
  let firstAddMenuItem = $state<HTMLButtonElement>();

  type StatusFilter = 'all' | 'active' | 'inactive' | 'pooled';
  let statusFilter = $state<StatusFilter>('all');
  let groupSearch = $state<Record<string, string>>({});
  let groupLimit = $state<Record<string, number>>({});

  function getGroupLimit(key: string): number {
    return groupLimit[key] ?? 20;
  }
  function loadMoreGroup(key: string, delta = 50) {
    groupLimit[key] = (groupLimit[key] ?? 20) + delta;
  }
  function showAllGroup(key: string, total: number) {
    groupLimit[key] = total;
  }

  function maskKey(key: string): string {
    if (!key) return '';
    const clean = key.trim();
    if (clean.length <= 14) return '••••••••';
    return clean.slice(0, 7) + '...' + clean.slice(-4);
  }

  function winLabel(name: string): string {
    if (name === '5-hour') return '🕐 5h';
    if (name === 'weekly') return '📅 Week';
    if (name === 'daily') return '📅 Day';
    if (name === 'credits') return '💳 Credits';
    return name;
  }

  function fmtTokens(n: number): string {
    if (n >= 1000000) return (n / 1000000).toFixed(1) + 'M';
    if (n >= 1000) return (n / 1000).toFixed(1) + 'k';
    return String(n);
  }

  // Worst-case limit pressure across a connection's rate windows → drive inline chip color.
  function limitSeverity(bal: any): 'ok' | 'warn' | 'critical' {
    if (!bal?.rate_windows?.length) return 'ok';
    let worst: 'ok' | 'warn' | 'critical' = 'ok';
    for (const w of bal.rate_windows) {
      if (w.exceeded) return 'critical';
      if (w.cap > 0) {
        const pct = w.used / w.cap;
        if (pct >= 0.8) worst = 'warn';
      }
    }
    return worst;
  }

  function getProviderDomain(key: string, baseURL: string): string {
    const k = (key || '').toLowerCase();
    if (k.includes('xai') || k === 'x') return 'x.ai';
    if (k.includes('mimo') || k.includes('xiaomi')) return 'xiaomimimo.com';
    if (k.includes('openai')) return 'openai.com';
    if (k.includes('deepseek')) return 'deepseek.com';
    if (k.includes('openrouter')) return 'openrouter.ai';
    if (k.includes('anthropic')) return 'anthropic.com';
    if (k.includes('gemini') || k.includes('google')) return 'google.com';
    if (k.includes('groq')) return 'groq.com';
    if (k.includes('cerebras')) return 'cerebras.ai';
    if (k.includes('commandcode')) return 'commandcode.ai';
    if (k.includes('kilo')) return 'kilo.ai';
    if (k.includes('nvidia')) return 'nvidia.com';
    if (k.includes('cline')) return 'cline.bot';
    if (k.includes('qoder')) return 'qoder.com';
    if (k.includes('nous')) return 'nousresearch.com';
    if (k.includes('sumopod')) return 'sumopod.com';
    if (k.includes('srbyte')) return 'srbyte.dev';
    if (k.includes('octalabs')) return 'octalabs.id';
    if (baseURL) {
      try {
        const u = new URL(baseURL);
        return u.hostname.replace(/^www\./, '').replace(/^api\./, '');
      } catch {}
    }
    return '';
  }

  async function bulkEnableGroup(groupLabel: string, ids: string[]) {
    if (!ids.length) return;
    try {
      const res = await api.post<any>('/api/connections/bulk-enable', { ids });
      showToast(`Activated ${res.enabled_count ?? ids.length} accounts in ${groupLabel}`, 'success', 3000);
      await fetchConnections();
    } catch (e: any) {
      showToast('Failed to activate: ' + e.message, 'error');
    }
  }

  async function bulkDisableGroup(groupLabel: string, ids: string[]) {
    if (!ids.length) return;
    try {
      const res = await api.post<any>('/api/connections/bulk-disable', { ids });
      showToast(`Disabled ${res.disabled_count ?? ids.length} accounts in ${groupLabel}`, 'success', 3000);
      await fetchConnections();
    } catch (e: any) {
      showToast('Failed to disable: ' + e.message, 'error');
    }
  }

  function toggleBulkMode() {
    bulkMode = !bulkMode;
    selectedConnectionIds = new Set();
  }

  function toggleConnectionSelection(id: string) {
    const next = new Set(selectedConnectionIds);
    next.has(id) ? next.delete(id) : next.add(id);
    selectedConnectionIds = next;
  }

  async function actOnSelected(action: 'test' | 'enable' | 'disable' | 'delete') {
    const ids = [...selectedConnectionIds];
    if (!ids.length) return;
    try {
      if (action === 'test') {
        await startBulkTest('Selected Connections', ids);
        return;
      }
      if (action === 'delete' && !(await confirmAction({
        title: `Delete ${ids.length} selected connection${ids.length === 1 ? '' : 's'}?`,
        detail: 'Their credentials and model routes will be removed permanently.',
        confirmLabel: 'Delete connections',
        tone: 'danger'
      }))) return;
      await api.post(`/api/connections/bulk-${action}`, { ids });
      selectedConnectionIds = new Set();
      await fetchConnections();
    } catch (e: any) {
      showToast(`Bulk ${action} failed: ${e.message}`, 'error');
    }
  }

  async function toggleAddMenu() {
    addMenuOpen = !addMenuOpen;
    if (addMenuOpen) {
      await Promise.resolve();
      firstAddMenuItem?.focus();
    }
  }

  function closeAddMenu() {
    addMenuOpen = false;
    addMenuButton?.focus();
  }

  // Pool editing state
  let poolEditText = $state('');

  const filteredConnections = $derived.by(() => {
    let list = connections;
    if (statusFilter === 'active') {
      list = list.filter(c => c.is_active);
    } else if (statusFilter === 'inactive') {
      list = list.filter(c => !c.is_active);
    } else if (statusFilter === 'pooled') {
      list = list.filter(c => !!c.pool_id);
    }
    if (!searchQuery.trim()) return list;
    const q = searchQuery.toLowerCase();
    return list.filter(c =>
      c.name?.toLowerCase().includes(q) ||
      c.format?.toLowerCase().includes(q) ||
      c.pool_id?.toLowerCase().includes(q) ||
      c.base_url?.toLowerCase().includes(q)
    );
  });
  // Sort state for connections table
  type SortKey = 'name' | 'format' | 'priority' | 'pool' | 'models';
  let sortKey = $state<SortKey>('priority');
  let sortAsc = $state(false); // default: highest priority first

  function toggleSort(key: SortKey) {
    if (sortKey === key) { sortAsc = !sortAsc; } else { sortKey = key; sortAsc = true; }
  }

  const sortedConnections = $derived.by(() => {
    const list = [...filteredConnections];
    list.sort((a, b) => {
      let cmp = 0;
      switch (sortKey) {
        case 'name': cmp = (a.name || '').localeCompare(b.name || ''); break;
        case 'format': cmp = (a.format || '').localeCompare(b.format || ''); break;
        case 'priority': cmp = (a.priority || 0) - (b.priority || 0); break;
        case 'pool': cmp = (a.pool_id || '').localeCompare(b.pool_id || 'zzz'); break;
        case 'models': cmp = (a.models_count || 0) - (b.models_count || 0); break;
      }
      return sortAsc ? cmp : -cmp;
    });
    return list;
  });

  // Group connections by provider (base_url domain or pool_id)
  let collapsedGroups = $state<Set<string>>(new Set());
  let initializedCompactGroups = $state(false);

  $effect(() => {
    if (!initializedCompactGroups && groupedConnections.length > 0) {
      collapsedGroups = new Set(groupedConnections.map(group => group.key));
      initializedCompactGroups = true;
    }
  });

  function extractProvider(url: string): string {
    try {
      const host = new URL(url).hostname.replace(/^www\./, '');
      // e.g. "api.commandcode.ai" → "commandcode", "api.deepseek.com" → "deepseek"
      const parts = host.split('.');
      if (parts.length >= 3 && parts[0] === 'api') return parts[1];
      if (parts.length >= 2) return parts[parts.length - 2];
      return host;
    } catch { return url; }
  }

  const KNOWN_PROVIDER_LABELS: Record<string, string> = {
    'antigravity': 'Google Antigravity',
    'googleapis': 'Google Antigravity',
    'copilot': 'GitHub Copilot',
    'qoder': 'Qoder',
    'opencode': 'OpenCode Free',
    'xiaomimimo': 'Xiaomi MiMo',
    'mimo': 'Xiaomi MiMo',
    'x': 'xAI',
    'xai': 'xAI',
    'openai': 'OpenAI',
    'deepseek': 'DeepSeek',
    'openrouter': 'OpenRouter',
    'anthropic': 'Anthropic',
    'gemini': 'Google Gemini',
    'groq': 'Groq',
    'cerebras': 'Cerebras',
    'commandcode': 'CommandCode',
    'commandcode-alpha': 'CommandCode Alpha',
    'commandcode-api': 'CommandCode',
    'sumopod': 'SumoPod',
    'genfity': 'Genfity',
    'nousresearch': 'Nous Research',
    'poolside': 'Poolside',
    'kilo': 'Kilo Gateway',
    'tokenrouter': 'TokenRouter',
    'srbyte': 'SRByte',
    'octalabs': 'OctaLabs',
    'yogathedev': 'YogaTheDev'
  };

  const GENERIC_PREFIXES = new Set(['key', 'account', 'token', 'secret', 'sk', 'default', 'api', 'custom', 'imported']);

  function providerDisplayName(key: string, conns: any[]): string {
    const k = (key || '').toLowerCase();
    if (KNOWN_PROVIDER_LABELS[k]) {
      return KNOWN_PROVIDER_LABELS[k];
    }

    // Try to get a clean name: if all names share a non-generic prefix, use that
    const names = conns.map(c => c.name || '');
    if (names.length === 1 && names[0]) {
      return names[0];
    }

    // Find common prefix
    if (names.length > 0 && names[0]) {
      const first = names[0];
      let prefix = first;
      for (const n of names) {
        while (!n.startsWith(prefix) && prefix.length > 0) {
          prefix = prefix.slice(0, -1);
        }
      }
      prefix = prefix.replace(/[\s(-_—:]+$/, '').trim();
      if (prefix && !GENERIC_PREFIXES.has(prefix.toLowerCase()) && prefix.length >= 3) {
        return prefix;
      }
    }

    // Check base_url domain if key is still unknown
    if (conns.length > 0 && conns[0].base_url) {
      try {
        const host = new URL(conns[0].base_url).hostname.toLowerCase();
        for (const [sub, label] of Object.entries(KNOWN_PROVIDER_LABELS)) {
          if (host.includes(sub)) return label;
        }
      } catch {}
    }

    return key ? key.charAt(0).toUpperCase() + key.slice(1) : 'Custom Provider';
  }

  const groupedConnections = $derived.by(() => {
    const groups = new Map<string, { key: string; label: string; connections: any[]; active: number; totalModels: number; baseURL: string; formats: Set<string> }>();
    for (const conn of sortedConnections) {
      let key = conn.oauth_provider || conn.pool_id || extractProvider(conn.base_url || '');
      // Split CommandCode into two groups: official /v1/chat/completions vs
      // the alpha /alpha/generate endpoint (same base URL, different protocol).
      if (key.toLowerCase() === 'commandcode') {
        const cp = (conn.chat_path || '').toLowerCase();
        key = cp.includes('alpha') || cp.includes('generate') ? 'commandcode-alpha' : 'commandcode-api';
      }
      if (!groups.has(key)) {
        groups.set(key, { key, label: '', connections: [], active: 0, totalModels: 0, baseURL: conn.base_url || '', formats: new Set() });
      }
      const g = groups.get(key)!;
      g.connections.push(conn);
      if (conn.is_active) g.active++;
      g.totalModels = Math.max(g.totalModels, conn.models_count || 0); // unique count: max across accounts (shared models)
      if (conn.format) g.formats.add(conn.format);
    }
    // Set labels after grouping
    for (const g of groups.values()) {
      // A pool group is keyed by pool_id, not by provider. Using the common
      // name prefix there produced labels like "Open" for a pool holding
      // "OpenAI Production" and "OpenAI Backup"; derive the provider from the
      // base URL instead and mark it as a pool.
      const isPoolGroup = g.key !== '' && g.connections.every((c) => c.pool_id === g.key);
      if (isPoolGroup) {
        const providerKey = extractProvider(g.baseURL);
        g.label = `${providerDisplayName(providerKey, g.connections)} pool`;
      } else {
        g.label = providerDisplayName(g.key, g.connections);
      }
    }
    return [...groups.values()];
  });

  function toggleGroup(key: string) {
    const s = new Set(collapsedGroups);
    s.has(key) ? s.delete(key) : s.add(key);
    collapsedGroups = s;
  }

  // Close dropdown menu on outside click
  let openGroupMenuKey = $state<string | null>(null);

  $effect(() => {
    if (!openMenuConnId && !openGroupMenuKey && !addMenuOpen) return;
    function handleClick(e: MouseEvent) {
      const target = e.target as HTMLElement;
      if (!target.closest('.kebab-menu-container') && !target.closest('.group-actions-menu-container')) {
        openMenuConnId = null;
        openGroupMenuKey = null;
        addMenuOpen = false;
      }
    }
    document.addEventListener('click', handleClick, true);
    return () => document.removeEventListener('click', handleClick, true);
  });

  // Pool management state
  let pools = $state<{
    pool_id: string; num_accounts: number;
    success_count: number; fail_count: number;
    total_requests: number; success_rate: number;
    rate_limited: number; available_count: number;
  }[]>([]);
  let poolsLoading = $state(true);
  let editingPool = $state<string | null>(null); // connection id being pool-edited
  let reassigningPool = $state<string | null>(null); // connection id being reassigned
  let poolReassignTarget = $state(''); // target pool_id for reassign

  let form = $state({ name: '', base_url: '', api_key: '', format: 'openai', priority: 1, oauth_provider: '' as string, pool_id: '' as string });

  // Guided add flow: a preset prefills everything except the key, so the form
  // only asks for a key by default. Advanced fields stay behind a toggle.
  let activePreset = $state<{ name: string; domain: string } | null>(null);
  let formKeyLabel = $state('API Key');
  let formAdvanced = $state(false);
  const isMusePreset = $derived(!!activePreset && /muse/i.test(activePreset.name));
  const presetHelpURL = $derived(
    activePreset && activePreset.domain && !/^(localhost|127\.|0\.0\.0\.0|\[?::1\]?)/i.test(activePreset.domain)
      ? `https://${activePreset.domain}`
      : ''
  );
  let createdResult = $state<{
    id: string;
    name: string;
    muse: boolean;
    syncing: boolean;
    models: number | null;
    syncFailed: boolean;
  } | null>(null);

  // Test-before-save state for the new-connection form
  let testingForm = $state(false);
  // Rich result envelope: backend returns {data, error, hint, latency_ms, success, message}
  // plus the error object with {message, type, code, param}. We surface all of it in the UI.
  let testResult = $state<{
    success: boolean;
    message?: string;
    error?: { message: string; type: string; code: string; param?: string };
    hint?: string;
    latency_ms?: number;
    models_count?: number;
    // Evidence for the expiry rotation: when this account's paid period ends,
    // and how many times it has refused for credits. Informational — the
    // operator decides what to do; nothing here disables the account.
    subscription_ends_at?: string;
    credit_limit_hits?: number;
    fallback?: string;
  } | null>(null);
  let testBounce = $state(false); // triggers bounce animation on Test button

  const summary = $derived({
    total: connections.length,
    active: connections.filter(c => c.is_active).length,
    inactive: connections.filter(c => !c.is_active).length,
    pooled: connections.filter(c => !!c.pool_id).length,
    formats: [...new Set(connections.map(c => c.format))].length,
    pools: pools.length
  });

  const activeOAuthSessions = $derived(oauthSessions.filter((s) => s.status === 'active'));

  const oauthBannerProviders = $derived.by(() => {
    const providers = [...new Set(activeOAuthSessions.map((s) => s.provider))];
    return providers.map((provider) => ({
      provider,
      sessions: activeOAuthSessions.filter((s) => s.provider === provider).length,
      rollup: oauthAccountProviders.find((p) => p.provider === provider),
      labels: oauthAccountRows
        .filter((account) => account.provider === provider && account.health !== 'revoked' && account.account_label)
        .map((account) => account.account_label as string)
        .slice(0, 3)
    }));
  });

  function formatLabel(format: string): string {
    switch ((format || '').toLowerCase()) {
      case 'openai':
        return 'OpenAI-compatible';
      case 'anthropic':
        return 'Anthropic';
      case 'gemini':
        return 'Gemini';
      case 'commandcode':
        return 'CommandCode';
      case 'qoder':
        return 'Qoder';
      case 'windsurf':
        return 'Windsurf';
      case 'antigravity':
        return 'Antigravity';
      default:
        return format || 'unknown';
    }
  }

  function oauthProviderLabel(provider: string): string {
    return brandForProvider(provider).company || provider;
  }

  // Categories as a key→{label,icon,color} map (derived from API state)
  const categoryMap = $derived(
    categories.reduce((acc, c) => {
      acc[c.key] = { label: c.label, icon: c.icon, color: c.color, is_builtin: c.is_builtin, sort_order: c.sort_order };
      return acc;
    }, {} as Record<string, any>)
  );

  // Get connected preset names
  const connectedNames = $derived(new Set(connections.map(c => c.name?.toLowerCase())));

  const filteredPresets = $derived(
    presetSearch
      ? presets.filter((p: any) =>
          p.name.toLowerCase().includes(presetSearch.toLowerCase()) ||
          p.domain.toLowerCase().includes(presetSearch.toLowerCase())
        )
      : presets
  );

  const groupedPresets = $derived(
    categories.reduce((acc, cat) => {
      acc[cat.key] = filteredPresets.filter((p: any) => p.category === cat.key);
      return acc;
    }, {} as Record<string, any[]>)
  );

  const activeCategories = $derived(
    categories
      .map(c => ({ ...c, count: groupedPresets[c.key]?.length || 0 }))
      .filter(c => c.count > 0)
      .sort((a, b) => a.sort_order - b.sort_order)
  );

  const categoryPresetCounts = $derived(
    categories.reduce((acc, c) => {
      acc[c.key] = presets.filter(p => p.category === c.key).length;
      return acc;
    }, {} as Record<string, number>)
  );

  function faviconUrl(domain: string, size = 32) {
    return `https://www.google.com/s2/favicons?domain=${domain}&sz=${size}`;
  }

  function pickOAuthIdePreset(p: OAuthIdePreset) {
    form = {
      name: p.name,
      base_url: p.base_url,
      api_key: '',
      format: p.format,
      priority: 5,
      oauth_provider: p.oauth_provider,
      pool_id: ''
    };
    activePreset = null;
    formKeyLabel = 'API Key';
    formAdvanced = true;
    testResult = null;
    showForm = true;
    setTimeout(() => {
      document.getElementById('add-connection-form')?.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }, 50);
  }

  const formUsesOAuth = $derived(!!form.oauth_provider?.trim());

  function oauthSessionActive(provider: string) {
    return oauthSessions.some((s) => s.provider === provider && s.status === 'active');
  }

  async function fetchOAuthLab() {
    try {
      const st = await api.get<{ enabled?: boolean }>('/api/oauth/status');
      oauthIdeEnabled = !!st.enabled;
      if (!st.enabled) {
        oauthSessions = [];
        oauthAccountProviders = [];
        return;
      }
      const sess = await api.get<{ data: { provider: string; status: string }[] }>('/api/oauth/sessions');
      oauthSessions = sess.data ?? [];
      try {
        const accounts = await api.get<OAuthAccountsResponse>('/api/oauth/accounts');
        oauthAccountProviders = accounts.providers ?? [];
        oauthAccountRows = accounts.accounts ?? [];
      } catch {
        oauthAccountProviders = [];
        oauthAccountRows = [];
      }
    } catch {
      oauthIdeEnabled = false;
      oauthSessions = [];
      oauthAccountProviders = [];
      oauthAccountRows = [];
    }
  }

  async function quickWireOAuth(provider: string) {
    wiringOAuth = provider;
    try {
      const res = await api.post<any>('/api/oauth/provision-connection', { provider });
      showToast(`${res.action === 'created' ? 'Wired' : 'Updated'} ${res.name}`, 'success');
      await fetchConnections();
    } catch (e: any) {
      showToast(e?.message || 'Wire failed', 'error');
    } finally {
      wiringOAuth = '';
    }
  }

  function openPresetPicker() {
    createdResult = null;
    presetsExpanded = true;
    setTimeout(() => {
      document.getElementById('preset-catalog')?.scrollIntoView({ behavior: 'smooth', block: 'start' });
    }, 50);
  }

  function startCustomForm() {
    createdResult = null;
    activePreset = null;
    formKeyLabel = 'API Key';
    formAdvanced = true;
    form = { name: '', base_url: '', api_key: '', format: 'openai', priority: 1, oauth_provider: '', pool_id: '' };
    testResult = null;
    showForm = true;
    setTimeout(() => {
      document.getElementById('add-connection-form')?.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }, 50);
  }

  function resetForm() {
    form = { name: '', base_url: '', api_key: '', format: 'openai', priority: 1, oauth_provider: '', pool_id: '' };
    activePreset = null;
    formKeyLabel = 'API Key';
    formAdvanced = false;
    testResult = null;
    testingForm = false;
    testBounce = false;
  }

  function pickPreset(preset: any) {
    const slug = preset.name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
    form = {
      name: slug,
      base_url: preset.base_url,
      api_key: '',
      format: preset.format,
      priority: 1,
      oauth_provider: '',
      pool_id: ''
    };
    activePreset = { name: preset.name, domain: preset.domain };
    formKeyLabel = preset.key_label || 'API Key';
    formAdvanced = false;
    testResult = null; // reset prior test result when picking a new preset
    showForm = true;
    setTimeout(() => {
      const formEl = document.getElementById('add-connection-form');
      formEl?.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }, 50);
  }

  async function fetchCategories() {
    categoriesLoading = true;
    try {
      const res = await api.get<any>('/api/preset-categories');
      const data = res.data || [];
      if (data.length === 0) {
        await api.post<any>('/api/preset-categories/seed', {});
        const res2 = await api.get<any>('/api/preset-categories');
        categories = res2.data || [];
      } else {
        categories = data;
      }
    } catch (e: any) {
      categories = [];
    } finally {
      categoriesLoading = false;
    }
  }

  async function fetchPresets() {
    presetsLoading = true;
    try {
      const res = await api.get<any>('/api/presets');
      const data = res.data || [];
      if (data.length === 0) {
        await api.post<any>('/api/presets/seed', {});
        const res2 = await api.get<any>('/api/presets');
        presets = res2.data || [];
      } else {
        presets = data;
      }
    } catch (e: any) {
      presets = [];
    } finally {
      presetsLoading = false;
    }
  }

  // Preset CRUD
  function startNewPreset() {
    editingPreset = null;
    presetForm = { name: '', domain: '', base_url: '', format: 'openai', key_label: 'API Key', category: categories[0]?.key || 'foundation' };
    showEditForm = true;
  }

  function startEditPreset(preset: any) {
    if (preset.is_builtin === 1) {
      showToast('Built-in presets are read-only', 'error');
      return;
    }
    editingPreset = preset;
    presetForm = {
      name: preset.name,
      domain: preset.domain,
      base_url: preset.base_url,
      format: preset.format,
      key_label: preset.key_label,
      category: preset.category
    };
    showEditForm = true;
  }

  async function savePreset() {
    if (!presetForm.name || !presetForm.domain || !presetForm.base_url) {
      showToast('Name, domain, and base URL are required', 'error');
      return;
    }
    savingPreset = true;
    try {
      if (editingPreset) {
        await api.put<any>(`/api/presets/${editingPreset.id}`, presetForm);
        showToast('Preset updated', 'success');
      } else {
        await api.post<any>('/api/presets', presetForm);
        showToast('Preset added', 'success');
      }
      showEditForm = false;
      await fetchPresets();
    } catch (e: any) {
      showToast('Failed to save: ' + e.message, 'error');
    } finally {
      savingPreset = false;
    }
  }

  async function deletePreset(preset: any) {
    if (preset.is_builtin === 1) {
      showToast('Built-in presets cannot be deleted', 'error');
      return;
    }
    if (!(await confirmAction({
      title: `Delete preset "${preset.name}"?`,
      detail: 'The preset will no longer be available when adding connections.',
      confirmLabel: 'Delete preset',
      tone: 'danger'
    }))) return;
    try {
      await api.delete<any>(`/api/presets/${preset.id}`);
      showToast('Preset deleted', 'success');
      await fetchPresets();
    } catch (e: any) {
      showToast('Failed to delete: ' + e.message, 'error');
    }
  }

  // Category CRUD
  function startNewCategory() {
    editingCategory = null;
    categoryForm = { key: '', label: '', icon: '📦', color: '#8b5cf6', sort_order: (categories.length + 1) * 10 };
    showCategoryForm = true;
  }

  function startEditCategory(cat: any) {
    editingCategory = cat;
    categoryForm = {
      key: cat.key,
      label: cat.label,
      icon: cat.icon,
      color: cat.color,
      sort_order: cat.sort_order
    };
    showCategoryForm = true;
  }

  function slugifyKey(s: string) {
    return s.toLowerCase().trim().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 31);
  }

  async function saveCategory() {
    if (!categoryForm.label) {
      showToast('Label is required', 'error');
      return;
    }
    if (!editingCategory && !categoryForm.key) {
      categoryForm.key = slugifyKey(categoryForm.label);
    }
    if (!editingCategory && !categoryForm.key) {
      showToast('Key is required (use letters, numbers, hyphens)', 'error');
      return;
    }
    savingCategory = true;
    try {
      if (editingCategory) {
        await api.put<any>(`/api/preset-categories/${editingCategory.key}`, {
          label: categoryForm.label,
          icon: categoryForm.icon,
          color: categoryForm.color,
          sort_order: categoryForm.sort_order
        });
        showToast('Category updated', 'success');
      } else {
        await api.post<any>('/api/preset-categories', categoryForm);
        showToast('Category added', 'success');
      }
      showCategoryForm = false;
      await fetchCategories();
    } catch (e: any) {
      showToast('Failed to save: ' + e.message, 'error');
    } finally {
      savingCategory = false;
    }
  }

  async function deleteCategory(cat: any) {
    if (cat.is_builtin === 1) {
      showToast('Built-in categories cannot be deleted', 'error');
      return;
    }
    if (categoryPresetCounts[cat.key] > 0) {
      showToast(`Cannot delete: ${categoryPresetCounts[cat.key]} preset(s) still use this category`, 'error');
      return;
    }
    if (!(await confirmAction({
      title: `Delete category "${cat.label}"?`,
      detail: 'Connections in this category are not deleted.',
      confirmLabel: 'Delete category',
      tone: 'danger'
    }))) return;
    try {
      await api.delete<any>(`/api/preset-categories/${cat.key}`);
      showToast('Category deleted', 'success');
      await fetchCategories();
    } catch (e: any) {
      showToast('Failed to delete: ' + e.message, 'error');
    }
  }

  onMount(async () => {
    await Promise.all([fetchPresets(), fetchConnections(), fetchCategories(), fetchOAuthLab(), fetchPools()]);
    fetchBalances(); // fire and forget — don't block page load
  });

  async function fetchConnections() {
    loading = true;
    try {
      const res = await api.get<any>('/api/connections');
      connections = res.data || [];
      connectionsLoadedAt = Date.now();
    } catch (e: any) { error = e.message; }
    finally { loading = false; }
  }


  async function fetchBalances() {
    balancesLoading = true;
    try {
      const res = await api.get<any>('/api/connections/balances');
      const map: Record<string, any> = {};
      for (const item of (res.data || [])) {
        map[item.id] = item.balance;
      }
      balances = map;
    } catch { balances = {}; }
    finally { balancesLoading = false; }
  }

  async function fetchPools() {
    poolsLoading = true;
    try {
      const res = await api.get<any>('/api/connections/pools');
      pools = (res.data || []).map((p: any) => ({
        pool_id: p.pool_id, num_accounts: p.num_accounts,
        success_count: p.success_count || 0, fail_count: p.fail_count || 0,
        total_requests: p.total_requests || 0, success_rate: p.success_rate || 0,
        rate_limited: p.rate_limited || 0, available_count: p.available_count || 0
      }));
    } catch {
      pools = [];
    }
    poolsLoading = false;
  }

  async function setPoolId(connId: string, poolId: string) {
    try {
      await api.patch('/api/connections', { id: connId, pool_id: poolId });
      connections = connections.map(c => c.id === connId ? { ...c, pool_id: poolId } : c);
      editingPool = null;
      await fetchPools();
    } catch (e: any) {
      showToast('Failed to update pool: ' + e.message, 'error');
    }
  }

  async function toggleActive(conn: any) {
    const nextActive = conn.is_active ? 0 : 1;
    try {
      await api.patch('/api/connections', { id: conn.id, is_active: nextActive });
      connections = connections.map(c => c.id === conn.id ? { ...c, is_active: nextActive } : c);
    } catch (e: any) {
      error = e.message;
      showToast('Gagal mengubah status koneksi: ' + e.message, 'error');
    }
  }

  let connTestStatus = $state<Record<string, { ok: boolean; latency?: number; error?: string }>>({});

  async function testConn(id: string) {
    testing = id;
    try {
      const res = await api.post<any>('/api/connections/test', { id });
      if (res.success) {
        connTestStatus[id] = { ok: true, latency: res.latency_ms ?? 0 };
        const msg = res.models_count != null
          ? `Connection OK · ${res.models_count} model(s) · ${res.latency_ms ?? 0}ms`
          : (res.message || 'Connection OK');
        showToast(msg, 'success', 3000, res.fallback ? { message: `via ${res.fallback}`, code: 'reachable' } : undefined);
      } else {
        // Pass the full envelope to the rich toast renderer
        const err = res.error && typeof res.error === 'object' ? res.error : { message: String(res.error || 'unknown'), type: 'unknown', code: 'unknown' };
        connTestStatus[id] = { ok: false, error: err.message || err.code || 'failed' };
        showToast('Connection test failed', 'error', 6000, {
          code: err.code,
          type: err.type,
          param: err.param,
          message: err.message,
          hint: res.hint,
        });
      }
    } catch (e: any) {
      // The api wrapper throws a rich Error with .envelope/.detail when the
      // server returned a non-2xx envelope. Only treat it as a network error
      // when there's no envelope (true transport failure).
      const env = e?.envelope;
      if (env && env.error) {
        const err = (typeof env.error === 'object') ? env.error : { message: String(env.error), type: 'unknown', code: 'unknown' };
        connTestStatus[id] = { ok: false, error: err.message || err.code || 'failed' };
        showToast('Connection test failed', 'error', 6000, {
          code: err.code, type: err.type, param: err.param,
          message: err.message, hint: env.hint,
        });
      } else {
        connTestStatus[id] = { ok: false, error: e.message || 'network error' };
        showToast('Test request failed', 'error', 6000, {
          code: 'request_failed', type: 'network_error',
          message: e.message || 'unknown',
        });
      }
    } finally { testing = null; }
  }

  // --- Bulk Test & Purge ---
  let bulkTesting = $state(false);
  let bulkTargetName = $state('');
  let bulkResult = $state<any | null>(null);
  let showBulkModal = $state(false);
  let bulkActing = $state(false);

  async function startBulkTest(targetName: string, ids?: string[], baseUrl?: string) {
    bulkTesting = true;
    bulkTargetName = targetName;
    bulkResult = null;
    showBulkModal = true;
    try {
      const payload: any = {};
      if (ids && ids.length > 0) {
        payload.ids = ids;
      } else if (baseUrl) {
        payload.base_url = baseUrl;
      } else {
        payload.all = true;
      }
      const res = await api.post<any>('/api/connections/bulk-test', payload);
      bulkResult = res;
      if (res?.results && Array.isArray(res.results)) {
        for (const item of res.results) {
          connTestStatus[item.id] = {
            ok: item.status === 'ok',
            latency: item.latency_ms,
            error: item.error
          };
        }
      }
    } catch (e: any) {
      showToast('Bulk test failed: ' + (e.message || 'network error'), 'error');
      showBulkModal = false;
    } finally {
      bulkTesting = false;
    }
  }

  async function purgeFailedConnections() {
    if (!bulkResult?.failed_ids?.length) return;
    bulkActing = true;
    try {
      const res = await api.post<any>('/api/connections/bulk-delete', { ids: bulkResult.failed_ids });
      showToast(`Deleted ${res.deleted_count ?? bulkResult.failed_ids.length} failed connection(s)`, 'success', 4000);
      showBulkModal = false;
      bulkResult = null;
      await fetchConnections();
    } catch (e: any) {
      showToast('Delete failed: ' + (e.message || 'error'), 'error');
    } finally {
      bulkActing = false;
    }
  }

  async function disableFailedConnections() {
    if (!bulkResult?.failed_ids?.length) return;
    bulkActing = true;
    try {
      const res = await api.post<any>('/api/connections/bulk-disable', { ids: bulkResult.failed_ids });
      showToast(`Disabled ${res.disabled_count ?? bulkResult.failed_ids.length} connection(s)`, 'success', 4000);
      showBulkModal = false;
      bulkResult = null;
      await fetchConnections();
    } catch (e: any) {
      showToast('Disable failed: ' + (e.message || 'error'), 'error');
    } finally {
      bulkActing = false;
    }
  }

  async function syncModels(id: string) {
    syncing = id;
    try {
      await api.post('/api/models/sync/' + id);
      await fetchConnections();
    } catch (e: any) { error = e.message; }
    finally { syncing = null; }
  }

  // --- Models viewer (per-connection modal) ---
  async function openModelsViewer(conn: any) {
    viewingModelsOf = conn;
    modelsList = [];
    modelsSearch = '';
    modelTestState = {};
    bulkModelTesting = false;
    bulkModelTestSummary = null;
    // If connection is part of a group, load models from ALL connections in the group
    const group = groupedConnections.find(g => g.connections.some(c => c.id === conn.id));
    if (group && group.connections.length > 1) {
      await loadModelsForGroup(group.connections.map(c => c.id));
    } else {
      await loadModelsForConnection(conn.id);
    }
  }

  function closeModelsViewer() {
    if (bulkModelTesting) {
      bulkCancelRequested = true;
    }
    viewingModelsOf = null;
    modelsList = [];
    modelsSearch = '';
    modelSyncing = false;
    modelTestState = {};
    bulkModelTesting = false;
    bulkModelTestSummary = null;
    bulkCancelRequested = false;
  }

  async function loadModelsForGroup(connIds: string[]) {
    modelsLoading = true;
    try {
      // Load models from all connections in parallel, merge and deduplicate
      const results = await Promise.allSettled(
        connIds.map(id => api.get<any>(`/api/models/discovered?connection_id=${encodeURIComponent(id)}`))
      );
      const seen = new Map<string, any>();
      for (const r of results) {
        if (r.status === 'fulfilled') {
          const models = r.value?.data || [];
          for (const m of models) {
            if (!seen.has(m.model_id)) {
              seen.set(m.model_id, m);
            } else {
              // Keep the one that's active, or the newer one
              const existing = seen.get(m.model_id);
              if (m.is_active === 1 && existing.is_active !== 1) {
                seen.set(m.model_id, m);
              }
            }
          }
        }
      }
      modelsList = [...seen.values()];
    } catch (e: any) {
      modelsList = [];
      showToast('Failed to load models: ' + (e.message || 'unknown'), 'error');
    } finally {
      modelsLoading = false;
    }
  }

  async function loadModelsForConnection(connId: string) {
    modelsLoading = true;
    try {
      const res = await api.get<any>(`/api/models/discovered?connection_id=${encodeURIComponent(connId)}`);
      modelsList = res.data || [];
    } catch (e: any) {
      // Fall back to the sync endpoint shape (sometimes the GET handler returns the same data)
      try {
        const res2 = await api.get<any>(`/api/models/sync?connection_id=${encodeURIComponent(connId)}`);
        modelsList = res2.data || [];
      } catch (e2: any) {
        modelsList = [];
        showToast('Failed to load models: ' + (e.message || 'unknown'), 'error');
      }
    } finally {
      modelsLoading = false;
    }
  }

  async function syncModelsInViewer(connId: string) {
    modelSyncing = true;
    try {
      // Find all connections in the same group
      const group = groupedConnections.find(g => g.connections.some(c => c.id === connId));
      const connIds = (group && group.connections.length > 1)
        ? group.connections.filter(c => c.is_active).map(c => c.id)
        : [connId];

      // Sync all connections in the group (parallel)
      const results = await Promise.allSettled(
        connIds.map(id => api.post<any>('/api/models/sync/' + id, {}))
      );
      const totalSynced = results.reduce((sum, r) => {
        if (r.status === 'fulfilled') {
          return sum + (r.value?.synced ?? r.value?.data?.models_count ?? 0);
        }
        return sum;
      }, 0);

      // Refresh: viewer list (from group) + connection card counts
      if (group && group.connections.length > 1) {
        await Promise.all([loadModelsForGroup(group.connections.map(c => c.id)), fetchConnections()]);
      } else {
        await Promise.all([loadModelsForConnection(connId), fetchConnections()]);
      }

      const syncedCount = results.filter(r => r.status === 'fulfilled').length;
      if (connIds.length > 1) {
        showToast(`Synced ${totalSynced || 'models'} across ${syncedCount}/${connIds.length} accounts`, 'success');
      } else if (totalSynced > 0) {
        showToast(`Synced ${totalSynced} model(s)`, 'success');
      } else {
        showToast('Sync complete', 'success');
      }
    } catch (e: any) {
      // The sync endpoint requires the connection to be active. Show a helpful hint.
      const env = e?.envelope;
      const msg = env?.error?.message || e.message || 'unknown';
      showToast('Sync failed: ' + msg, 'error', 5000, {
        code: env?.error?.code || 'sync_failed',
        type: env?.error?.type || 'sync_error',
        message: msg,
        hint: env?.hint || 'connection must be active to sync models',
      });
    } finally {
      modelSyncing = false;
    }
  }

  async function toggleModelActive(connId: string, modelId: string, currentActive: number) {
    togglingModelId = modelId;
    // Optimistic update
    const next = currentActive === 1 ? 0 : 1;
    modelsList = modelsList.map(m =>
      m.model_id === modelId ? { ...m, is_active: next } : m
    );
    try {
      await api.post<any>('/api/models/sync/' + connId, {
        action: 'toggle',
        modelId,
        active: next === 1
      });
    } catch (e: any) {
      // Revert
      modelsList = modelsList.map(m =>
        m.model_id === modelId ? { ...m, is_active: currentActive } : m
      );
      showToast('Failed to toggle model: ' + (e.message || 'unknown'), 'error');
    } finally {
      togglingModelId = null;
    }
  }

  async function copyModelId(modelId: string) {
    try {
      await navigator.clipboard.writeText(modelId);
      showToast(`Copied: ${modelId}`, 'success', 2000);
    } catch {
      showToast('Copy failed (browser blocked clipboard)', 'error');
    }
  }

  // testModel sends a minimal chat-completion with this model to its upstream
  // connection to verify the model is actually callable (not just "active").
  async function testModel(connId: string, model: any) {
    const mid = model.model_id;
    modelTestState = { ...modelTestState, [mid]: { status: 'testing' } };
    try {
      const res = await api.post<any>('/api/models/test', {
        model_id: mid,
        connection_id: connId
      });
      const st = res.status || (res.success ? 'ok' : 'error');
      const msg = res.message || '';
      modelTestState = {
        ...modelTestState,
        [mid]: {
          status: st,
          latency_ms: res.latency_ms ?? null,
          http_status: res.http_status ?? null,
          message: msg,
          body: res.body ?? ''
        }
      };
    } catch (e: any) {
      modelTestState = {
        ...modelTestState,
        [mid]: { status: 'error', message: e.message || 'request failed' }
      };
    }
  }

  // testAllModels runs an orderly sequential queue (concurrency = 1) across all
  // models of the currently-viewed connection. Testing sequentially prevents
  // triggering provider concurrency caps, WAF blocks, or HTTP 429 rate limits.
  async function testAllModels(connId: string) {
    if (bulkModelTesting) return;
    bulkModelTesting = true;
    bulkCancelRequested = false;
    bulkModelTestSummary = null;

    // Target currently visible models (or filtered list if user searched)
    const targetModels = (modelsSearch ? filteredModels : modelsList).slice();
    if (targetModels.length === 0) {
      bulkModelTesting = false;
      return;
    }

    bulkTotalCount = targetModels.length;
    bulkCurrentIndex = 0;

    // Mark all target models as queued initially
    const queuedState: Record<string, any> = {};
    for (const m of targetModels) {
      queuedState[m.model_id] = { status: 'queued' };
    }
    modelTestState = { ...modelTestState, ...queuedState };

    let okCount = 0;
    let failedCount = 0;

    for (let i = 0; i < targetModels.length; i++) {
      if (bulkCancelRequested) {
        // Remove 'queued' status from remaining un-tested models
        const updated = { ...modelTestState };
        for (let j = i; j < targetModels.length; j++) {
          if (updated[targetModels[j].model_id]?.status === 'queued') {
            delete updated[targetModels[j].model_id];
          }
        }
        modelTestState = updated;
        break;
      }

      const m = targetModels[i];
      bulkCurrentIndex = i + 1;
      bulkModelTestSummary = `Queue: ${bulkCurrentIndex}/${bulkTotalCount} (${okCount} OK, ${failedCount} err)`;

      // Set this single model to testing
      modelTestState = {
        ...modelTestState,
        [m.model_id]: { status: 'testing' }
      };

      try {
        const res = await api.post<any>('/api/models/test', {
          model_id: m.model_id,
          connection_id: connId
        });
        const isOk = res.status === 'ok';
        if (isOk) okCount++; else failedCount++;
        modelTestState = {
          ...modelTestState,
          [m.model_id]: {
            status: res.status,
            latency_ms: res.latency_ms ?? null,
            http_status: res.http_status ?? null,
            message: res.message || '',
            body: res.body ?? ''
          }
        };
      } catch (e: any) {
        failedCount++;
        modelTestState = {
          ...modelTestState,
          [m.model_id]: { status: 'error', message: e.message || 'request failed' }
        };
      }

      // Small pacing delay between requests (300ms) to allow upstream rate-limit window to relax
      if (i < targetModels.length - 1 && !bulkCancelRequested) {
        await new Promise(r => setTimeout(r, 300));
      }
    }

    bulkModelTesting = false;
    if (bulkCancelRequested) {
      bulkModelTestSummary = `Halted at ${bulkCurrentIndex}/${bulkTotalCount} · ${okCount} OK · ${failedCount} failed`;
      showToast(bulkModelTestSummary, 'warning', 4000);
    } else {
      bulkModelTestSummary = `${bulkTotalCount} tested · ${okCount} OK · ${failedCount} failed`;
      showToast(bulkModelTestSummary, failedCount > 0 ? (okCount > 0 ? 'warning' : 'error') : 'success', 4000);
    }
  }

  function stopBulkTesting() {
    bulkCancelRequested = true;
  }

  const filteredModels = $derived(
    modelsSearch
      ? modelsList.filter((m: any) =>
          m.model_id?.toLowerCase().includes(modelsSearch.toLowerCase()) ||
          m.model_name?.toLowerCase().includes(modelsSearch.toLowerCase()) ||
          m.owned_by?.toLowerCase().includes(modelsSearch.toLowerCase())
        )
      : modelsList
  );

  const modelsStats = $derived({
    total: modelsList.length,
    active: modelsList.filter((m: any) => m.is_active === 1).length,
    inactive: modelsList.filter((m: any) => m.is_active !== 1).length,
    owners: new Set(modelsList.map((m: any) => m.owned_by).filter(Boolean)).size
  });

  async function deleteConn(id: string) {
    if (!(await confirmAction({
      title: 'Delete this connection?',
      detail: 'Its credential and model routes will be removed permanently.',
      confirmLabel: 'Delete connection',
      tone: 'danger'
    }))) return;
    try {
      await api.delete('/api/connections/' + id);
      connections = connections.filter(c => c.id !== id);
      delete balances[id];
      showToast('Connection deleted', 'success');
    } catch (e: any) { error = e.message; showToast('Delete failed: ' + e.message, 'error'); }
  }

  async function testNewConnection() {
    if (!form.base_url) {
      showToast('Base URL is required to test', 'error');
      return;
    }
    // Bounce animation: trigger and clear after animation completes
    testBounce = true;
    setTimeout(() => { testBounce = false; }, 600);
    testingForm = true;
    testResult = null;
    try {
      const res = await api.post<any>('/api/connections/test', {
        base_url: form.base_url,
        api_key: formUsesOAuth ? '' : form.api_key,
        format: form.format,
        oauth_provider: form.oauth_provider || undefined
      });
      // Capture the full standard envelope
      testResult = {
        success: !!res.success,
        message: res.message,
        error: res.error && typeof res.error === 'object' ? res.error : (res.error ? { message: String(res.error), type: 'unknown', code: 'unknown' } : undefined),
        hint: res.hint,
        latency_ms: res.latency_ms,
        models_count: res.models_count,
        fallback: res.fallback
      };
      if (res.success) {
        showToast(res.message || 'Connection test passed!', 'success');
        // Auto-fill name from URL host if user hasn't typed one
        if (!form.name) {
          try {
            const u = new URL(form.base_url);
            form.name = u.hostname.replace(/^api\./, '').replace(/\./g, '-');
          } catch { /* ignore */ }
        }
      } else {
        // Toast gets a compact summary; the inline banner shows the full details
        const e = testResult.error;
        const summary = e ? `${e.code || 'error'}: ${(e.message || '').slice(0, 80)}` : 'Test failed';
        showToast(summary, 'error');
      }
    } catch (e: any) {
      // The api wrapper throws a rich Error with .envelope (full body) and .detail (error obj).
      // When the request itself failed (network/CORS), .envelope will be undefined.
      const env = e?.envelope;
      if (env && env.error) {
        const err = (typeof env.error === 'object') ? env.error : { message: String(env.error), type: 'unknown', code: 'unknown' };
        testResult = {
          success: false,
          error: err,
          hint: env.hint,
          latency_ms: env.latency_ms,
        };
        const summary = `${err.code || 'error'}: ${(err.message || '').slice(0, 80)}`;
        showToast(summary, 'error');
      } else {
        // Real network/transport failure (CORS, DNS, offline, etc.)
        testResult = {
          success: false,
          error: { message: e.message || 'Test request failed', type: 'network_error', code: 'request_failed' }
        };
        showToast('Test request failed: ' + (e.message || 'unknown'), 'error');
      }
    } finally {
      testingForm = false;
    }
  }

  async function createConn() {
    // Save is blocked until test passes. Clicking the disabled-looking Save
    // button triggers a bounce on the Test button to draw the user's eye.
    if (!testResult?.success) {
      // Trigger bounce on Test button
      testBounce = true;
      setTimeout(() => { testBounce = false; }, 600);
      return;
    }
    const savedName = form.name;
    const savedBaseURL = form.base_url;
    const muse = isMusePreset || /muse/i.test(savedName) || /muse2api|:18610/.test(savedBaseURL);
    try {
      const res = await api.post<any>('/api/connections', form);
      const id = res?.id || res?.data?.id || '';
      await fetchConnections();
      showForm = false;
      resetForm();
      if (id) void finishCreatedConnection(id, savedName, muse);
    } catch (e: any) { error = e.message; }
  }

  // After create: import models automatically and show a "what next" card.
  async function finishCreatedConnection(id: string, name: string, muse: boolean) {
    createdResult = { id, name, muse, syncing: true, models: null, syncFailed: false };
    try {
      await api.post('/api/models/sync/' + id);
      await fetchConnections();
      const conn = connections.find(c => c.id === id);
      if (createdResult?.id === id) {
        createdResult = { ...createdResult, syncing: false, models: conn?.models_count ?? null };
      }
    } catch {
      if (createdResult?.id === id) {
        createdResult = { ...createdResult, syncing: false, syncFailed: true };
      }
    }
  }

  function cancelForm() {
    showForm = false;
    resetForm();
  }

  // --- Curl Import ---
  async function importFromCurl() {
    if (!curlText.trim()) return;
    curlImporting = true;
    curlResult = null;
    try {
      const res = await api.post<any>('/api/connections/import-curl', { curl: curlText.trim() });
      const d = res.data || res;
      curlResult = { success: true, ...d };
      showToast(`Imported: ${d.name} · ${d.discovery?.models_count ?? 0} models`, 'success');
      await fetchConnections();
      showCurlImport = false;
      curlText = '';
    } catch (e: any) {
      const msg = e?.envelope?.error || e.message || 'Import failed';
      curlResult = { success: false, error: msg };
      showToast('Curl import failed: ' + msg, 'error');
    } finally {
      curlImporting = false;
    }
  }

  function openManage(tab: 'presets' | 'categories') {
    manageTab = tab;
    showManageModal = true;
  }
</script>

<TabNav tabs={__tabs} />


<div style="animation: fadeInUp 0.4s ease-out;">
  <section class="conn-header" aria-labelledby="connections-title">
    <div class="conn-header-icon">
      <Link2 size={22} />
    </div>
    <div class="conn-header-text">
      <h1 id="connections-title">
        Connections
        <span class="conn-header-pill">{summary.active} active</span>
      </h1>
      <p>API keys and OAuth sessions that make provider models routable. Add an account, test it, then enable what you trust.</p>
    </div>
    <div class="conn-header-actions">
      {#if connectionsLoadedAt}
        <span class="conn-updated">Updated {new Date(connectionsLoadedAt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}</span>
      {/if}
      <a href="/dashboard/quickstart" class="conn-guide-link">Connection guide <ChevronRight size={14} /></a>
    </div>
  </section>

  <div class="stats-strip">
    {#each [
      { label: 'Total', value: summary.total, tone: 'neutral', hint: 'All connections on this gateway.' },
      { label: 'Active', value: summary.active, tone: 'ok', hint: 'Enabled connections that can serve requests.' },
      { label: 'Inactive', value: summary.inactive, tone: summary.inactive > 0 ? 'warn' : 'neutral', hint: 'Connections currently disabled.' },
      { label: 'Formats', value: summary.formats, tone: 'ready', hint: 'Distinct wire formats (OpenAI-compatible, Anthropic, Gemini, …).' },
      { label: 'Pools', value: summary.pools, tone: 'ready', hint: 'Load-balancing pools grouping several keys.' }
    ] as stat}
      <div class="stat-cell" title={stat.hint}>
        <div class="stat-value {stat.tone}">{stat.value}</div>
        <div class="stat-label">{stat.label}</div>
      </div>
    {/each}
  </div>

  {#if oauthBannerProviders.length > 0}
    <section class="oauth-banner" aria-label="Connected OAuth providers">
      <div class="oauth-banner-head">
        <div class="oauth-banner-title">
          <Sparkles size={16} />
          <strong>OAuth Providers</strong>
          <span class="lab-chip"><FlaskConical size={11} /> Experimental</span>
          <span class="oauth-banner-count">
            {activeOAuthSessions.length} active session{activeOAuthSessions.length === 1 ? '' : 's'}
          </span>
        </div>
        <a href="/dashboard/oauth-ide" class="conn-guide-link">
          Manage in OAuth Providers <ChevronRight size={13} />
        </a>
      </div>
      <div class="oauth-banner-list">
        {#each oauthBannerProviders as entry}
          {@const brand = brandForProvider(entry.provider)}
          {@const state = wireState(entry.rollup)}
          <div class="oauth-banner-item">
            <span class="oauth-brand-dot" style="background: {brand.color}; box-shadow: 0 0 6px {brand.color};"></span>
            <div class="oauth-banner-item-main">
              <strong>{oauthProviderLabel(entry.provider)}</strong>
              <span class="oauth-banner-sub">
                {#if entry.labels.length}
                  <span class="oauth-banner-accounts" title={entry.labels.join(', ')}>{entry.labels.join(', ')}</span> ·
                {/if}
                {entry.rollup
                  ? `${entry.rollup.active} active · ${entry.rollup.expiring} expiring${entry.rollup.restricted > 0 ? ` · ${entry.rollup.restricted} restricted` : ''}`
                  : `${entry.sessions} session${entry.sessions === 1 ? '' : 's'} active`}
              </span>
            </div>
            {#if entry.rollup}
              <span class="wire-chip {state}">{wireStateLabel(entry.rollup)}</span>
            {:else}
              <span class="wire-chip">Session active</span>
            {/if}
          </div>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Toolbar: Title + Search + Actions -->
  <div class="conn-toolbar">
    <div class="conn-toolbar-left">
      <h3 class="conn-toolbar-title">Provider accounts</h3>
      <div class="conn-filter-chips">
        <button 
          class="filter-chip" 
          class:active={statusFilter === 'all'} 
          onclick={() => statusFilter = 'all'}
        >
          All <span class="chip-count">{summary.total}</span>
        </button>
        <button 
          class="filter-chip chip-active" 
          class:active={statusFilter === 'active'} 
          onclick={() => statusFilter = 'active'}
        >
          <span class="status-dot-sm active"></span>
          Active <span class="chip-count">{summary.active}</span>
        </button>
        {#if summary.inactive > 0}
          <button 
            class="filter-chip chip-inactive" 
            class:active={statusFilter === 'inactive'} 
            onclick={() => statusFilter = 'inactive'}
          >
            <span class="status-dot-sm inactive"></span>
            Inactive <span class="chip-count">{summary.inactive}</span>
          </button>
        {/if}
        {#if summary.pooled > 0}
          <button 
            class="filter-chip chip-pooled" 
            class:active={statusFilter === 'pooled'} 
            onclick={() => statusFilter = 'pooled'}
          >
            <Layers size={11} />
            Pooled <span class="chip-count">{summary.pooled}</span>
          </button>
        {/if}
      </div>
    </div>
    <div class="conn-toolbar-center">
      <div class="conn-search-wrap">
        <Search size={14} class="conn-search-icon" />
        <input
          class="input-field conn-search-input"
          placeholder="Search name, key, url, pool..."
          aria-label="Search connections"
          bind:value={searchQuery}
        />
        {#if searchQuery}
          <button class="conn-search-clear" onclick={() => searchQuery = ''} aria-label="Clear search">
            <X size={12} />
          </button>
        {/if}
      </div>
    </div>
    <div class="conn-toolbar-right">
      <button class="btn-secondary conn-toolbar-btn" class:active={bulkMode} onclick={toggleBulkMode} aria-pressed={bulkMode}><Zap size={14} /><span class="conn-toolbar-btn-label">{bulkMode ? 'Exit bulk mode' : 'Bulk mode'}</span></button>
      {#if bulkMode}
        <button class="btn-secondary conn-toolbar-btn flex items-center gap-1.5" onclick={() => startBulkTest('All Connections')} disabled={bulkTesting} title="Test all connections"><TestTube2 size={14} /><span class="conn-toolbar-btn-label">Test all</span></button>
      {/if}
      <button class="btn-secondary conn-toolbar-btn" onclick={() => { loading = true; fetchConnections(); fetchPools(); }} title="Refresh connections" aria-label="Refresh"><RefreshCw size={15} /></button>
      <div class="group-actions-menu-container" style="position:relative">
        <button bind:this={addMenuButton} class="btn-primary conn-toolbar-btn" onclick={toggleAddMenu} onkeydown={(e) => { if (e.key === 'ArrowDown') { e.preventDefault(); toggleAddMenu(); } }} aria-haspopup="menu" aria-expanded={addMenuOpen}><Plus size={15} /><span class="conn-toolbar-btn-label">Add</span><ChevronDown size={13}/></button>
        {#if addMenuOpen}
          <div class="conn-dropdown add-menu" role="menu" tabindex="-1" onkeydown={(e) => { if (e.key === 'Escape') { e.preventDefault(); closeAddMenu(); } }}>
            <button bind:this={firstAddMenuItem} class="conn-dropdown-item add-menu-primary" role="menuitem" onclick={() => { addMenuOpen=false; openPresetPicker(); }}><Sparkles size={13}/> Choose a provider</button>
            <button class="conn-dropdown-item" role="menuitem" onclick={() => { addMenuOpen=false; startCustomForm(); }}><Link2 size={13}/> Custom provider (advanced)</button>
            <button class="conn-dropdown-item" role="menuitem" onclick={() => { addMenuOpen=false; showCurlImport=true; curlResult=null; }}><Copy size={13}/> Import curl</button>
          </div>
        {/if}
      </div>
    </div>
  </div>

  <p class="conn-help">
    A green dot means the connection can serve requests. <strong>Pools</strong> load-balance several keys; OAuth accounts
    are managed on <a href="/dashboard/oauth-ide">OAuth Providers</a>.
  </p>

  {#if bulkMode}
    <div class="bulk-selection-bar" role="region" aria-label="Bulk selection controls">
      <strong>{selectedConnectionIds.size} selected</strong>
      <button class="btn-secondary" onclick={() => actOnSelected('test')} disabled={!selectedConnectionIds.size}>Test selected</button>
      <button class="btn-secondary" onclick={() => actOnSelected('enable')} disabled={!selectedConnectionIds.size}>Enable selected</button>
      <button class="btn-secondary" onclick={() => actOnSelected('disable')} disabled={!selectedConnectionIds.size}>Disable selected</button>
      <button class="btn-secondary" onclick={() => actOnSelected('delete')} disabled={!selectedConnectionIds.size}>Delete selected</button>
    </div>
  {/if}


  <!-- Create form -->
  {#if showForm}
    <div id="add-connection-form" class="card mb-5" style="animation: fadeInScale 0.3s ease-out;">
      <div class="flex items-center justify-between mb-4">
        <div>
          <h3 style="font-size: 15px; font-weight: 600; color: var(--color-fg-0); margin: 0;">
            {form.name ? `New: ${form.name}` : 'New Connection'}
          </h3>
          <p class="form-subtitle">Paste the provider's API key, then test it before saving.</p>
        </div>
        <button class="btn-secondary" style="padding: 4px 10px; font-size: 12px;" onclick={cancelForm}>
          <X size={14} /> Cancel
        </button>
      </div>
      {#if activePreset}
        <div class="guided-provider">
          <img
            src={faviconUrl(activePreset.domain, 32)}
            alt=""
            width="24" height="24"
            class="guided-provider-icon"
            onerror={(e) => { (e.currentTarget as HTMLImageElement).style.display = 'none'; }}
          />
          <div class="guided-provider-meta">
            <strong>{activePreset.name}</strong>
            <code>{form.base_url}</code>
          </div>
          <button type="button" class="btn-secondary" style="padding: 4px 10px; font-size: 11px;" onclick={openPresetPicker}>
            Change
          </button>
        </div>
      {/if}
      <div class="grid grid-cols-1 md:grid-cols-2" style="gap: 12px;">
        <div>
          <label for="connection-name" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Connection name</label>
          <input id="connection-name" class="input-field" bind:value={form.name} placeholder="My Provider" />
        </div>
        <div>
          <label for="connection-api-key" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">
            {formUsesOAuth ? 'API Key (OAuth session)' : formKeyLabel}
          </label>
          {#if formUsesOAuth}
            <div class="input-field" style="font-size: 12px; color: var(--color-fg-2); padding: 10px 12px; background: var(--color-bg-body);">
              Uses OAuth IDE session for <code>{form.oauth_provider}</code> — authorize on <a href="/dashboard/oauth-ide">OAuth Providers</a> first.
              <button type="button" class="btn-secondary" style="margin-left: 8px; padding: 2px 8px; font-size: 11px;" onclick={() => { form.oauth_provider = ''; }}>Clear OAuth</button>
            </div>
          {:else}
            <input id="connection-api-key" class="input-field" type="password" bind:value={form.api_key} placeholder="Paste your API key" />
            {#if activePreset}
              {#if isMusePreset}
                <a class="field-help" href="/dashboard/muse">Manage Muse accounts →</a>
              {:else if presetHelpURL}
                <a class="field-help" href={presetHelpURL} target="_blank" rel="noopener">Where do I get this key? →</a>
              {/if}
            {/if}
          {/if}
        </div>
        {#if !activePreset || formAdvanced}
          <div>
            <label for="connection-base-url" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Base URL</label>
            <input id="connection-base-url" class="input-field" bind:value={form.base_url} placeholder="https://api.openai.com/v1" />
          </div>
          <div>
            <label for="connection-format" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Format</label>
            <select id="connection-format" class="input-field" bind:value={form.format}>
              <option value="openai">OpenAI</option>
              <option value="anthropic">Anthropic</option>
              <option value="gemini">Gemini</option>
            </select>
          </div>
          <div style="grid-column: 1 / -1;">
            <label for="connection-pool-id" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">
              Pool ID <span style="font-size: 10px; color: var(--color-fg-3); font-weight: 400;">(optional — group multiple API keys for load balancing)</span>
            </label>
            <div style="display: flex; align-items: center; gap: 6px; background: var(--color-bg-card); border: 1px solid var(--color-border); border-radius: 8px; padding: 2px 2px 2px 10px;">
              <Layers size={14} style="color: var(--color-fg-3); flex-shrink: 0;" />
              <input id="connection-pool-id" class="input-field" bind:value={form.pool_id} placeholder="e.g. openai-prod" style="border: none; padding: 6px 4px; background: transparent; flex: 1; min-width: 0;" />
              {#if pools.length > 0}
                <select
                  style="font-size: 11px; padding: 6px 8px; border: none; border-left: 1px solid var(--color-border); border-radius: 0; background: transparent; color: var(--color-fg-2); cursor: pointer; font-family: var(--font-mono); width: auto; flex-shrink: 0;"
                  onchange={(e: Event) => { form.pool_id = (e.target as HTMLSelectElement).value; }}
                >
                  <option value="">pick existing…</option>
                  {#each pools as p}
                    <option value={p.pool_id}>{p.pool_id}</option>
                  {/each}
                </select>
              {/if}
            </div>
          </div>
        {/if}
      </div>
      {#if activePreset}
        <div style="margin-top: 10px;">
          <button type="button" class="advanced-toggle" onclick={() => (formAdvanced = !formAdvanced)} aria-expanded={formAdvanced}>
            {formAdvanced ? 'Hide advanced settings' : 'Advanced settings'}
            <ChevronDown size={12} style="transform: rotate({formAdvanced ? 180 : 0}deg); transition: transform .15s ease;" />
          </button>
        </div>
      {/if}
      {#if isMusePreset}
        <div class="provider-note">
          <span style="width: 6px; height: 6px; border-radius: 50%; background: var(--color-success); flex-shrink: 0;"></span>
          Muse accounts are managed on the Muse page — after saving, log in remotely or import cookies there.
          <a href="/dashboard/muse">Open Muse accounts →</a>
        </div>
      {/if}
      <!-- Test result banner — rich OpenAI-standard error display -->
      {#if testResult}
        <div style="margin-top: 12px; border-radius: 10px; overflow: hidden; border: 1px solid {testResult.success ? 'rgba(16,185,129,0.25)' : 'rgba(239,68,68,0.25)'}; background: {testResult.success ? 'rgba(16,185,129,0.04)' : 'rgba(239,68,68,0.04)'};">
          {#if testResult.success}
            <!-- Success header -->
            <div style="padding: 10px 12px; display: flex; align-items: center; gap: 10px;">
              <div style="width: 24px; height: 24px; border-radius: 50%; background: var(--color-success); display: flex; align-items: center; justify-content: center; flex-shrink: 0;">
                <Check size={14} color="white" />
              </div>
              <div style="flex: 1; min-width: 0;">
                <div style="font-size: 12px; font-weight: 600; color: var(--color-success);">Connection verified</div>
                <div style="font-size: 11px; color: var(--color-fg-2);">
                  {testResult.models_count ?? 0} model(s) available · {testResult.latency_ms ?? 0}ms{#if testResult.fallback} · via {testResult.fallback}{/if}
                </div>
              </div>
            </div>
          {:else}
            {@const err = testResult.error}
            <!-- Error header -->
            <div style="padding: 10px 12px; display: flex; align-items: center; gap: 10px; border-bottom: 1px solid rgba(239,68,68,0.15);">
              <div style="width: 24px; height: 24px; border-radius: 50%; background: var(--color-error, #ef4444); display: flex; align-items: center; justify-content: center; flex-shrink: 0; color: white; font-size: 14px; font-weight: 700;">×</div>
              <div style="flex: 1; min-width: 0;">
                <div style="font-size: 12px; font-weight: 600; color: var(--color-error, #ef4444);">Connection failed</div>
                <div style="font-size: 11px; color: var(--color-fg-2);">
                  {testResult.latency_ms ?? 0}ms{#if err?.code} · {err.code}{/if}
                </div>
              </div>
            </div>
            <!-- Error details -->
            {#if err}
              <div style="padding: 10px 12px; font-size: 12px; line-height: 1.5;">
                <!-- Type + code badges -->
                <div style="display: flex; gap: 6px; flex-wrap: wrap; margin-bottom: 8px;">
                  {#if err.code}
                    <span style="padding: 2px 8px; border-radius: 4px; font-size: 10px; font-weight: 600; font-family: ui-monospace, SFMono-Regular, monospace; background: rgba(239,68,68,0.12); color: #dc2626; border: 1px solid rgba(239,68,68,0.2);">
                      {err.code}
                    </span>
                  {/if}
                  {#if err.type}
                    <span style="padding: 2px 8px; border-radius: 4px; font-size: 10px; font-weight: 500; font-family: ui-monospace, SFMono-Regular, monospace; background: rgba(107,114,128,0.1); color: var(--color-fg-2); border: 1px solid var(--color-border);">
                      {err.type}
                    </span>
                  {/if}
                  {#if err.param}
                    <span style="padding: 2px 8px; border-radius: 4px; font-size: 10px; font-weight: 500; font-family: ui-monospace, SFMono-Regular, monospace; background: rgba(245,158,11,0.1); color: #d97706; border: 1px solid rgba(245,158,11,0.2);">
                      param: {err.param}
                    </span>
                  {/if}
                </div>
                <!-- Upstream message -->
                {#if err.message}
                  <div style="color: var(--color-fg); word-wrap: break-word; max-height: 80px; overflow-y: auto; padding: 6px 8px; background: rgba(0,0,0,0.03); border-radius: 4px; font-family: ui-monospace, SFMono-Regular, monospace; font-size: 11px;">
                    {err.message}
                  </div>
                {/if}
                <!-- Hint (actionable suggestion) -->
                {#if testResult.hint}
                  <div style="margin-top: 8px; display: flex; align-items: flex-start; gap: 6px; padding: 6px 8px; background: rgba(59,130,246,0.06); border-radius: 4px; border-left: 3px solid #3b82f6;">
                    <span style="font-size: 12px; line-height: 1.4;">💡</span>
                    <span style="font-size: 11px; color: var(--color-fg); line-height: 1.4;">{testResult.hint}</span>
                  </div>
                {/if}
              </div>
            {/if}
          {/if}
        </div>
      {/if}

      <div class="flex justify-end gap-2 mt-4">
        <button
          class="btn-secondary flex items-center gap-1 {testBounce ? 'bounce-highlight' : ''}"
          style="padding: 8px 14px; font-size: 12px;"
          onclick={testNewConnection}
          disabled={testingForm || !form.base_url}
        >
          {#if testingForm}
            <span class="inline-block" style="width: 12px; height: 12px; border: 2px solid var(--color-border); border-top-color: var(--color-primary); border-radius: 50%; animation: spin 0.8s linear infinite;"></span>
            Testing...
          {:else}
            <TestTube2 size={14} /> Test Connection
          {/if}
        </button>
        <button
          class="btn-primary {testResult?.success ? '' : 'btn-disabled-look'}"
          onclick={createConn}
          style={!testResult?.success ? 'opacity: 0.5; cursor: not-allowed;' : ''}
          title={!testResult?.success ? 'Click Test Connection first' : ''}
        >
          {testResult?.success ? 'Save Connection' : 'Save'}
        </button>
      </div>
    </div>
  {/if}

  {#if createdResult}
    <div class="card created-card" role="status">
      <div class="created-icon"><CheckCircle2 size={18} /></div>
      <div class="created-body">
        <strong>{createdResult.name} connected</strong>
        <p class="muted small">
          {#if createdResult.syncing}
            Importing models from the provider…
          {:else if createdResult.syncFailed}
            Connection saved. Run “Sync Models” from the connection menu to retry the import.
          {:else if createdResult.models != null}
            {createdResult.models} model(s) ready to use.
          {:else}
            Connection ready.
          {/if}
          {#if createdResult.muse}
            Muse accounts are managed separately — log in or import cookies on the Muse page.
          {/if}
        </p>
        <div class="created-actions">
          {#if createdResult.muse}
            <a class="btn-primary" href="/dashboard/muse">Open Muse accounts</a>
          {/if}
          <a class="btn-secondary" href="/dashboard/playground">Open Playground</a>
          <a class="btn-secondary" href="/dashboard/keys">Create API key</a>
          <button class="btn-secondary" onclick={() => (createdResult = null)}>Dismiss</button>
        </div>
      </div>
    </div>
  {/if}

  <!-- Curl Import -->
  {#if showCurlImport}
    <div class="card mb-5" style="animation: fadeInScale 0.3s ease-out;">
      <div class="flex items-center justify-between mb-4">
        <div class="flex items-center gap-2">
          <Copy size={16} style="color: var(--color-primary);" />
          <h3 style="font-size: 15px; font-weight: 600; color: var(--color-fg-0); margin: 0;">Import from Curl</h3>
          <span style="font-size: 11px; color: var(--color-fg-3);">Paste a curl command from any provider docs</span>
        </div>
      </div>
      <textarea
        class="input-field"
        aria-label="Curl command"
        bind:value={curlText}
        placeholder="curl https://api.example.com/v1/chat/completions -H Authorization: Bearer *** -H Content-Type: application/json -d 'JSON_BODY'"
        style="width: 100%; min-height: 100px; font-family: ui-monospace, SFMono-Regular, monospace; font-size: 11px; resize: vertical;"
        rows="4"
      ></textarea>
      {#if curlResult?.success}
        <div style="margin-top: 10px; padding: 8px 12px; border-radius: 8px; background: rgba(16,185,129,0.06); border: 1px solid rgba(16,185,129,0.2);">
          <div style="font-size: 12px; font-weight: 600; color: var(--color-success);">✅ Imported: {curlResult.name}</div>
          <div style="font-size: 11px; color: var(--color-fg-2); margin-top: 2px;">
            Base URL: {curlResult.base_url}{#if curlResult.discovery} · {curlResult.discovery.models_count} models discovered{/if}
          </div>
        </div>
      {:else if curlResult?.error}
        <div style="margin-top: 10px; padding: 8px 12px; border-radius: 8px; background: rgba(239,68,68,0.06); border: 1px solid rgba(239,68,68,0.2);">
          <div style="font-size: 12px; font-weight: 600; color: var(--color-error);">❌ Import failed</div>
          <div style="font-size: 11px; color: var(--color-fg-2); margin-top: 2px;">{curlResult.error}</div>
        </div>
      {/if}
      <div class="flex justify-end gap-2 mt-3">
        <button class="btn-primary flex items-center gap-2" onclick={importFromCurl} disabled={curlImporting || !curlText.trim()}>
          {#if curlImporting}
            <span class="inline-block" style="width: 12px; height: 12px; border: 2px solid var(--color-border); border-top-color: white; border-radius: 50%; animation: spin 0.8s linear infinite;"></span>
            Importing...
          {:else}
            <Copy size={14} /> Import & Discover
          {/if}
        </button>
      </div>
    </div>
  {/if}

  <!-- Quick Helpers bar (optional accordions) -->
  {#if presetsExpanded}
    <!-- Provider Preset Catalog (Toggled via Toolbar) -->
    <div id="preset-catalog" class="card mb-5" style="padding: 0; overflow: hidden; animation: fadeInScale 0.25s ease-out;">
      <div style="padding: 14px 20px; border-bottom: 1px solid var(--color-border); display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; background: var(--color-bg-body);">
        <div class="flex items-center gap-2">
          <Sparkles size={16} style="color: var(--color-primary);" />
          <h3 style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin: 0;">Choose a provider</h3>
          <span style="font-size: 11px; color: var(--color-fg-3);">Pick one — only the API key is needed</span>
        </div>
        <div class="flex items-center gap-2">
          <div class="relative" style="width: 200px;">
            <Search size={13} class="absolute" style="left: 8px; top: 50%; transform: translateY(-50%); color: var(--color-fg-3); pointer-events: none;" />
            <input
              class="input-field"
              placeholder="Search presets..."
              aria-label="Search presets"
              bind:value={presetSearch}
              style="padding-left: 28px; font-size: 11px; padding-top: 4px; padding-bottom: 4px;"
            />
          </div>
          <button class="btn-secondary" style="padding: 4px 8px; font-size: 11px;" onclick={() => openManage('presets')}>
            <Settings size={12} /> Manage
          </button>
          <button class="btn-secondary" style="padding: 4px 8px; font-size: 11px;" onclick={() => presetsExpanded = false}>
            <X size={12} /> Close
          </button>
        </div>
      </div>

      <div style="padding: 14px 20px;">
        {#each activeCategories as cat}
          {#if groupedPresets[cat.key]?.length > 0}
            <div style="margin-bottom: 14px;">
              <div style="display: flex; align-items: center; gap: 8px; margin-bottom: 8px;">
                <span style="font-size: 12px;">{cat.icon}</span>
                <span style="font-size: 11px; font-weight: 700; color: var(--color-fg-2); text-transform: uppercase;">{cat.label}</span>
                <span style="font-size: 10px; color: {cat.color}; background: {cat.color}15; padding: 1px 6px; border-radius: 8px; font-weight: 600;">{groupedPresets[cat.key].length}</span>
                <div style="flex: 1; height: 1px; background: var(--color-border);"></div>
              </div>
              <div style="display: grid; grid-template-columns: repeat(auto-fill, minmax(150px, 1fr)); gap: 8px;">
                {#each groupedPresets[cat.key] as preset (preset.id)}
                  {@const isConnected = connectedNames.has(preset.name.toLowerCase().replace(/\s+/g, '-'))}
                  <button
                    onclick={() => { pickPreset(preset); presetsExpanded = false; }}
                    class="preset-card"
                    style="all: unset; display: flex; align-items: center; gap: 8px; padding: 8px 10px; border-radius: 8px; border: 1px solid var(--color-border); background: var(--color-bg-card); cursor: pointer; transition: all 0.15s ease;"
                  >
                    <img
                      src={faviconUrl(preset.domain, 32)}
                      alt=""
                      width="20" height="20"
                      style="border-radius: 4px; flex-shrink: 0;"
                      onerror={(e) => { (e.currentTarget as HTMLImageElement).style.display = 'none'; }}
                    />
                    <div style="min-width: 0; flex: 1;">
                      <div style="font-size: 11px; font-weight: 600; color: var(--color-fg-0); white-space: nowrap; overflow: hidden; text-overflow: ellipsis;">{preset.name}</div>
                      <div style="font-size: 9px; color: var(--color-fg-3); text-transform: uppercase;">{preset.format}</div>
                    </div>
                  </button>
                {/each}
              </div>
            </div>
          {/if}
        {/each}
      </div>
    </div>
  {/if}

  <!-- Add/Edit Preset Modal -->
  {#if showEditForm}
    <div class="modal-root">
      <button type="button" class="modal-backdrop" aria-label="Close preset dialog" onclick={() => showEditForm = false}></button>
      <div class="card modal-panel" role="dialog" aria-modal="true" aria-label={editingPreset ? 'Edit preset' : 'New preset'} style="max-width: 480px; padding: 24px;">
        <div class="flex items-center justify-between mb-4">
          <h3 style="font-size: 16px; font-weight: 600; color: var(--color-fg-0); margin: 0;">
            {editingPreset ? 'Edit Preset' : 'New Provider Preset'}
          </h3>
          <button onclick={() => showEditForm = false} aria-label="Close dialog" style="all: unset; cursor: pointer; color: var(--color-fg-3); padding: 4px;">
            <X size={18} />
          </button>
        </div>
        <div style="display: flex; flex-direction: column; gap: 12px;">
          <div>
            <label for="preset-name" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Name *</label>
            <input id="preset-name" class="input-field" bind:value={presetForm.name} placeholder="My Provider" />
          </div>
          <div>
            <label for="preset-domain" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Domain (for favicon) *</label>
            <input id="preset-domain" class="input-field" bind:value={presetForm.domain} placeholder="myprovider.com" />
          </div>
          <div>
            <label for="preset-base-url" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Base URL *</label>
            <input id="preset-base-url" class="input-field" bind:value={presetForm.base_url} placeholder="https://api.myprovider.com/v1" />
          </div>
          <div class="grid grid-cols-2" style="gap: 12px;">
            <div>
              <label for="preset-format" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Format</label>
              <select id="preset-format" class="input-field" bind:value={presetForm.format}>
                <option value="openai">OpenAI</option>
                <option value="anthropic">Anthropic</option>
                <option value="gemini">Gemini</option>
              </select>
            </div>
            <div>
              <label for="preset-category" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Category</label>
              <select id="preset-category" class="input-field" bind:value={presetForm.category}>
                {#each categories as cat}
                  <option value={cat.key}>{cat.icon} {cat.label}</option>
                {/each}
              </select>
            </div>
          </div>
          <div>
            <label for="preset-key-label" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">API Key Label</label>
            <input id="preset-key-label" class="input-field" bind:value={presetForm.key_label} placeholder="API Key" />
          </div>
        </div>
        <div class="flex justify-end gap-2 mt-5">
          <button class="btn-secondary" onclick={() => showEditForm = false} disabled={savingPreset}>Cancel</button>
          <button class="btn-primary flex items-center gap-1" onclick={savePreset} disabled={savingPreset}>
            <Save size={14} />
            {savingPreset ? 'Saving...' : (editingPreset ? 'Update' : 'Add Preset')}
          </button>
        </div>
      </div>
    </div>
  {/if}

  <!-- Add/Edit Category Modal -->
  {#if showCategoryForm}
    <div class="modal-root">
      <button type="button" class="modal-backdrop" aria-label="Close category dialog" onclick={() => showCategoryForm = false}></button>
      <div class="card modal-panel" role="dialog" aria-modal="true" aria-label={editingCategory ? 'Edit category' : 'New category'} style="max-width: 440px; padding: 24px;">
        <div class="flex items-center justify-between mb-4">
          <h3 style="font-size: 16px; font-weight: 600; color: var(--color-fg-0); margin: 0;">
            {editingCategory ? 'Edit Category' : 'New Category'}
          </h3>
          <button onclick={() => showCategoryForm = false} aria-label="Close dialog" style="all: unset; cursor: pointer; color: var(--color-fg-3); padding: 4px;">
            <X size={18} />
          </button>
        </div>
        <div style="display: flex; flex-direction: column; gap: 12px;">
          {#if !editingCategory}
            <div>
              <label for="cat-key" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Key (slug, auto-generated from label if empty)</label>
              <input id="cat-key" class="input-field" bind:value={categoryForm.key} placeholder="my-category" />
            </div>
          {:else}
            <div style="font-size: 12px; color: var(--color-fg-3);">
              Key: <code style="background: var(--color-bg-3); padding: 1px 6px; border-radius: 3px; font-family: var(--font-mono);">{editingCategory.key}</code>
              {#if editingCategory.is_builtin === 1}
                <span style="font-size: 9px; color: var(--color-fg-3); padding: 1px 5px; background: var(--color-bg-3); border-radius: 3px; text-transform: uppercase; letter-spacing: 0.3px; margin-left: 6px;">built-in</span>
              {/if}
            </div>
          {/if}
          <div>
            <label for="cat-label" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Label *</label>
            <input id="cat-label" class="input-field" bind:value={categoryForm.label} placeholder="My Category" />
          </div>
          <div class="grid grid-cols-2" style="gap: 12px;">
            <div>
              <label for="cat-icon" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Icon (emoji)</label>
              <input id="cat-icon" class="input-field" bind:value={categoryForm.icon} placeholder="📦" maxlength="4" style="font-size: 16px;" />
            </div>
            <div>
              <label for="cat-color" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Color</label>
              <div style="display: flex; gap: 6px; align-items: center;">
                <input id="cat-color" type="color" bind:value={categoryForm.color} style="width: 36px; height: 32px; padding: 0; border: 1px solid var(--color-border); border-radius: 6px; cursor: pointer;" />
                <input class="input-field" bind:value={categoryForm.color} placeholder="#8b5cf6" style="flex: 1; font-family: var(--font-mono); font-size: 12px;" />
              </div>
            </div>
          </div>
          <div>
            <label for="cat-order" style="font-size: 12px; font-weight: 500; color: var(--color-fg-2); display: block; margin-bottom: 4px;">Sort Order (lower = first)</label>
            <input id="cat-order" type="number" class="input-field" bind:value={categoryForm.sort_order} />
          </div>
        </div>
        <div class="flex justify-end gap-2 mt-5">
          <button class="btn-secondary" onclick={() => showCategoryForm = false} disabled={savingCategory}>Cancel</button>
          <button class="btn-primary flex items-center gap-1" onclick={saveCategory} disabled={savingCategory}>
            <Save size={14} />
            {savingCategory ? 'Saving...' : (editingCategory ? 'Update' : 'Add Category')}
          </button>
        </div>
      </div>
    </div>
  {/if}

  <!-- Manage Modal (Tabbed: Presets | Categories) -->
  {#if showManageModal}
    <div class="modal-root">
      <button type="button" class="modal-backdrop" aria-label="Close preset manager" onclick={() => showManageModal = false}></button>
      <div class="card modal-panel" role="dialog" aria-modal="true" aria-label="Manage presets and categories" style="max-width: 600px; max-height: 80vh; padding: 0; display: flex; flex-direction: column;">
        <!-- Tabs -->
        <div style="display: flex; border-bottom: 1px solid var(--color-border);">
          <button
            onclick={() => manageTab = 'presets'}
            style="all: unset; flex: 1; padding: 14px 20px; cursor: pointer; font-size: 13px; font-weight: 600; text-align: center; color: {manageTab === 'presets' ? 'var(--color-primary)' : 'var(--color-fg-3)'}; border-bottom: 2px solid {manageTab === 'presets' ? 'var(--color-primary)' : 'transparent'};"
          >
            Presets ({presets.length})
          </button>
          <button
            onclick={() => manageTab = 'categories'}
            style="all: unset; flex: 1; padding: 14px 20px; cursor: pointer; font-size: 13px; font-weight: 600; text-align: center; color: {manageTab === 'categories' ? 'var(--color-primary)' : 'var(--color-fg-3)'}; border-bottom: 2px solid {manageTab === 'categories' ? 'var(--color-primary)' : 'transparent'};"
          >
            Categories ({categories.length})
          </button>
          <button onclick={() => showManageModal = false} aria-label="Close dialog" style="all: unset; cursor: pointer; color: var(--color-fg-3); padding: 14px 16px;">
            <X size={16} />
          </button>
        </div>

        <div style="overflow-y: auto; flex: 1; padding: 8px 0;">
          {#if manageTab === 'presets'}
            {#each presets as preset (preset.id)}
              <div style="display: flex; align-items: center; gap: 12px; padding: 10px 20px; border-bottom: 1px solid var(--color-border-light);">
                <img src={faviconUrl(preset.domain, 32)} alt={preset.name} width="20" height="20" style="border-radius: 4px; flex-shrink: 0;" onerror={(e) => { (e.currentTarget as HTMLImageElement).style.display = 'none'; }} />
                <div style="flex: 1; min-width: 0;">
                  <div style="font-size: 13px; font-weight: 600; color: var(--color-fg-0);">{preset.name}</div>
                  <div style="font-size: 11px; color: var(--color-fg-3); font-family: var(--font-mono); white-space: nowrap; overflow: hidden; text-overflow: ellipsis;">{preset.base_url}</div>
                </div>
                <div style="display: flex; align-items: center; gap: 6px;">
                  {#if preset.is_builtin === 1}
                    <span style="font-size: 9px; color: var(--color-fg-3); padding: 2px 6px; background: var(--color-bg-3); border-radius: 4px; text-transform: uppercase; letter-spacing: 0.3px;">built-in</span>
                  {/if}
                  <span style="font-size: 9px; color: {categoryMap[preset.category]?.color || 'var(--color-fg-3)'}; padding: 2px 6px; background: {(categoryMap[preset.category]?.color || 'var(--color-fg-3)')}15; border-radius: 4px; text-transform: uppercase; letter-spacing: 0.3px;">{categoryMap[preset.category]?.icon || ''} {categoryMap[preset.category]?.label || preset.category}</span>
                </div>
                <div style="display: flex; gap: 4px;">
                  {#if preset.is_builtin !== 1}
                    <button onclick={() => { showManageModal = false; startEditPreset(preset); }} style="all: unset; display: flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 5px; cursor: pointer; color: var(--color-fg-2); background: var(--color-bg-3);" title="Edit">
                      <Pencil size={12} />
                    </button>
                    <button onclick={() => deletePreset(preset)} style="all: unset; display: flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 5px; cursor: pointer; color: var(--color-error, #ef4444); background: rgba(239,68,68,0.1);" title="Delete">
                      <Trash2 size={12} />
                    </button>
                  {/if}
                </div>
              </div>
            {/each}
          {:else}
            {#each [...categories].sort((a, b) => a.sort_order - b.sort_order) as cat}
              <div style="display: flex; align-items: center; gap: 12px; padding: 10px 20px; border-bottom: 1px solid var(--color-border-light);">
                <div style="width: 32px; height: 32px; border-radius: 8px; background: {cat.color}20; display: flex; align-items: center; justify-content: center; flex-shrink: 0; font-size: 16px;">
                  {cat.icon}
                </div>
                <div style="flex: 1; min-width: 0;">
                  <div style="font-size: 13px; font-weight: 600; color: var(--color-fg-0); display: flex; align-items: center; gap: 6px;">
                    {cat.label}
                    {#if cat.is_builtin === 1}
                      <span style="font-size: 9px; color: var(--color-fg-3); padding: 1px 5px; background: var(--color-bg-3); border-radius: 3px; text-transform: uppercase; letter-spacing: 0.3px;">built-in</span>
                    {/if}
                  </div>
                  <div style="font-size: 11px; color: var(--color-fg-3); font-family: var(--font-mono);">
                    key: {cat.key} · order: {cat.sort_order} · {categoryPresetCounts[cat.key] || 0} preset(s)
                  </div>
                </div>
                <div style="display: flex; gap: 4px;">
                  <button onclick={() => { showManageModal = false; startEditCategory(cat); }} style="all: unset; display: flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 5px; cursor: pointer; color: var(--color-fg-2); background: var(--color-bg-3);" title="Edit category">
                    <Pencil size={12} />
                  </button>
                  {#if cat.is_builtin !== 1}
                    <button onclick={() => deleteCategory(cat)} style="all: unset; display: flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 5px; cursor: pointer; color: var(--color-error, #ef4444); background: rgba(239,68,68,0.1);" title="Delete category">
                      <Trash2 size={12} />
                    </button>
                  {/if}
                </div>
              </div>
            {/each}
          {/if}
        </div>

        <div style="padding: 12px 20px; border-top: 1px solid var(--color-border); display: flex; justify-content: space-between; align-items: center;">
          {#if manageTab === 'presets'}
            <span style="font-size: 11px; color: var(--color-fg-3);">{presets.length} presets ({presets.filter(p => p.is_builtin === 1).length} built-in, {presets.filter(p => p.is_builtin !== 1).length} custom)</span>
            <button class="btn-primary flex items-center gap-1" style="padding: 6px 12px; font-size: 12px;" onclick={() => { showManageModal = false; startNewPreset(); }}>
              <Plus size={14} /> Add New
            </button>
          {:else}
            <span style="font-size: 11px; color: var(--color-fg-3);">{categories.length} categories ({categories.filter(c => c.is_builtin === 1).length} built-in, {categories.filter(c => c.is_builtin !== 1).length} custom)</span>
            <button class="btn-primary flex items-center gap-1" style="padding: 6px 12px; font-size: 12px;" onclick={() => { showManageModal = false; startNewCategory(); }}>
              <Plus size={14} /> Add New
            </button>
          {/if}
        </div>
      </div>
    </div>
  {/if}

  <!-- Pool Health Section (only when pools exist) -->
  {#if pools.length > 0}
    <div style="margin-bottom: 16px;">
      <h3 style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin-bottom: 10px; display: flex; align-items: center; gap: 6px;">
        <Layers size={16} style="color: var(--color-primary);" />
        Connection Pools
        <span class="badge" style="font-size: 10px; background: var(--color-primary-light); color: var(--color-primary);">{pools.length}</span>
      </h3>
      <div class="flex flex-wrap" style="gap: 10px;">
        {#each pools as pool}
          <button
            class="card"
            style="padding: 12px 16px; min-width: 200px; width: auto; cursor: pointer; user-select: none; border-left: 3px solid {pool.available_count > 0 ? 'var(--color-success)' : pool.rate_limited > 0 ? 'var(--color-error)' : 'var(--color-warning)'}; transition: all 0.15s; text-align: left;"
            onclick={() => { document.getElementById('pool-' + pool.pool_id)?.scrollIntoView({ behavior: 'smooth', block: 'start' }); }}
            onmouseenter={(e) => { e.currentTarget.style.transform = 'translateY(-2px)'; e.currentTarget.style.boxShadow = '0 4px 12px rgba(99,102,241,0.1)'; }}
            onmouseleave={(e) => { e.currentTarget.style.transform = ''; e.currentTarget.style.boxShadow = ''; }}
            title="Click to jump to {pool.pool_id} connections"
          >
            <div style="display: flex; align-items: center; gap: 8px; margin-bottom: 8px;">
              <div style="width: 8px; height: 8px; border-radius: 50%; background: {pool.available_count > 0 ? 'var(--color-success)' : 'var(--color-error)'}; box-shadow: 0 0 8px {pool.available_count > 0 ? 'rgba(16,185,129,0.4)' : 'rgba(239,68,68,0.4)'};"></div>
              <span style="font-size: 13px; font-weight: 600; color: var(--color-fg-0); font-family: var(--font-mono);">{pool.pool_id}</span>
              <span style="font-size: 10px; color: var(--color-fg-3); margin-left: auto;">{pool.num_accounts} acct</span>
            </div>
            <!-- Health mini-bars -->
            <div style="display: flex; gap: 6px; align-items: center;">
              <div style="flex: 1; height: 4px; background: var(--color-border); border-radius: 2px; overflow: hidden; display: flex;">
                {#if pool.total_requests > 0}
                  <div style="width: {(pool.success_count / pool.total_requests * 100).toFixed(0)}%; height: 100%; background: var(--color-success); border-radius: 2px 0 0 2px; transition: width 0.3s;"></div>
                  <div style="width: {(pool.fail_count / pool.total_requests * 100).toFixed(0)}%; height: 100%; background: var(--color-error); border-radius: 0 2px 2px 0; transition: width 0.3s;"></div>
                {:else}
                  <div style="flex: 1; height: 100%; background: var(--color-border); border-radius: 2px;"></div>
                {/if}
              </div>
              <span style="font-size: 10px; font-weight: 600; color: {pool.total_requests === 0 ? 'var(--color-fg-3)' : 'var(--color-fg-1)'}; font-family: var(--font-mono); white-space: nowrap;">{pool.total_requests === 0 ? '—%' : (pool.success_rate * 100).toFixed(0) + '%'}</span>
            </div>
            <div style="display: flex; gap: 10px; margin-top: 6px; font-size: 10px; color: var(--color-fg-3);">
              <span title="Requests served">✓ {pool.success_count}</span>
              <span title="Failed requests">✗ {pool.fail_count}</span>
              <span title="Rate-limited accounts" class:rate-limited={pool.rate_limited > 0} style="color: {pool.rate_limited > 0 ? 'var(--color-error)' : 'var(--color-fg-3)'};">⚠ {pool.rate_limited}</span>
              <span title="Healthy accounts" style="margin-left: auto; color: var(--color-success);">{pool.available_count} active</span>
            </div>
          </button>
        {/each}
      </div>
    </div>
  {/if}

  {#if loading}
    <Spinner />
  {:else if connections.length === 0}
    <div class="card" style="text-align: center;">
      <EmptyState title="No connections yet" description="Choose a provider, paste its API key, and Lintasan will verify the connection and import its models." />
      <div class="empty-actions">
        <button class="btn-primary" onclick={openPresetPicker}><Sparkles size={14} /> Choose a provider</button>
        <button class="btn-secondary" onclick={startCustomForm}><Link2 size={14} /> Custom provider</button>
        <button class="btn-secondary" onclick={() => { showCurlImport = true; curlResult = null; }}><Copy size={14} /> Import curl</button>
      </div>
      <div class="empty-steps">
        <div class="empty-step">
          <span class="empty-step-num">1</span>
          <div><strong>Choose a provider preset</strong><p>OpenAI, Anthropic, Gemini, local sidecars, and more.</p></div>
        </div>
        <div class="empty-step">
          <span class="empty-step-num">2</span>
          <div><strong>Paste the API key</strong><p>Each preset links to where the key lives. Nothing else to fill in.</p></div>
        </div>
        <div class="empty-step">
          <span class="empty-step-num">3</span>
          <div><strong>Test, save, done</strong><p>Lintasan verifies the key and imports the model list automatically.</p></div>
        </div>
      </div>
      <p class="empty-foot">
        Advanced options like <a href="/dashboard/oauth-ide">OAuth providers</a> and
        <a href="/dashboard/discover">free provider discovery</a> are available too.
      </p>
    </div>
  {:else}
    <!-- Connection Cards -->
    {#if sortedConnections.length === 0}
      <div class="card">
        <EmptyState title="No matching connections" description="Try adjusting your search filter." />
      </div>
    {:else}
      <div class="conn-groups">
        {#each groupedConnections as group (group.key)}
          {@const isCollapsed = collapsedGroups.has(group.key)}
          {@const dom = getProviderDomain(group.label, group.baseURL)}
          {@const pctActive = group.connections.length > 0 ? Math.round((group.active / group.connections.length) * 100) : 0}

          <div class="conn-group" class:collapsed={isCollapsed}>
            <!-- Unified Provider Header with Provider-level Test button -->
            <div class="conn-group-header">
              <div
                class="conn-group-toggle"
                role="button"
                tabindex="0"
                aria-expanded={!isCollapsed}
                aria-controls={`connection-group-${group.key}`}
                aria-label={`${group.label}, ${group.active} of ${group.connections.length} active`}
                onclick={() => toggleGroup(group.key)}
                onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggleGroup(group.key); } }}
              >
              <div class="conn-group-header-left">
                <span class="conn-group-chevron" class:rotated={!isCollapsed}><ChevronRight size={16} /></span>
                {#if dom}
                  <img 
                    src={faviconUrl(dom, 32)} 
                    alt="" 
                    class="provider-header-favicon" 
                    onerror={(e) => { (e.currentTarget as HTMLElement).style.display = 'none'; }}
                  />
                {/if}
                <div class="group-title-col">
                  <div class="group-title-row">
                    <span class="conn-group-label">{group.label}</span>
                    {#each [...group.formats] as fmt}
                      <span class="badge conn-format-badge" title="Wire format: {fmt}">{formatLabel(fmt)}</span>
                    {/each}
                    <span class="conn-group-count">{group.connections.length} {group.connections.length === 1 ? 'account' : 'accounts'}</span>
                  </div>
                  <span class="conn-group-suburl" title={group.baseURL}>{group.baseURL}</span>
                </div>
              </div>

              <div class="conn-group-header-right">
                <!-- Health Mini-Bar -->
                <div class="conn-group-health-wrap" title="{group.active} active out of {group.connections.length} ({pctActive}%)">
                  <div class="conn-group-health-bar">
                    <div 
                      class="conn-group-health-fill" 
                      style="width: {pctActive}%; background: {pctActive === 100 ? 'var(--color-success)' : pctActive === 0 ? 'var(--color-error)' : 'var(--color-warning)'};"
                    ></div>
                  </div>
                  <span class="conn-group-health-text">{group.active}/{group.connections.length}</span>
                </div>

                {#if group.totalModels > 0}
                  <span class="conn-group-stat">
                    <Cpu size={12} />
                    {group.totalModels} models
                  </span>
                {/if}
              </div>
              </div>

              <div class="conn-group-header-actions">
                  <button
                    class="btn-secondary conn-action-btn flex items-center gap-1.5"
                    style="padding: 4px 10px; font-size: 11px; font-weight: 600; border-color: rgba(59,130,246,0.35); background: rgba(59,130,246,0.06);"
                    onclick={() => startBulkTest(group.label, group.connections.map(c => c.id))}
                    disabled={bulkTesting}
                    title="Test all {group.connections.length} keys in {group.label}"
                  >
                    <Zap size={13} style="color: var(--color-primary);" />
                    <span>Test Provider ({group.connections.length})</span>
                  </button>
                  
                  <div class="group-actions-menu-container" style="position: relative;">
                    <button
                      class="btn-secondary conn-action-btn flex items-center gap-1"
                      style="padding: 4px 8px; font-size: 11px;"
                      onclick={() => { openGroupMenuKey = openGroupMenuKey === group.key ? null : group.key; }}
                      aria-label="Group actions"
                    >
                      <span>Actions</span>
                      <ChevronRight size={11} style="transform: rotate(90deg);" />
                    </button>
                    {#if openGroupMenuKey === group.key}
                      <div class="conn-dropdown" style="right: 0; min-width: 140px;">
                        {#if group.active < group.connections.length}
                          <button
                            class="conn-dropdown-item"
                            onclick={() => { openGroupMenuKey = null; bulkEnableGroup(group.label, group.connections.filter(c => !c.is_active).map(c => c.id)); }}
                          >
                            <CheckCircle2 size={13} style="color: var(--color-success);" /> Enable All ({group.connections.length - group.active})
                          </button>
                        {/if}
                        {#if group.active > 0}
                          <button
                            class="conn-dropdown-item"
                            onclick={() => { openGroupMenuKey = null; bulkDisableGroup(group.label, group.connections.filter(c => c.is_active).map(c => c.id)); }}
                          >
                            <ToggleLeft size={13} style="color: var(--color-fg-3);" /> Disable All ({group.active})
                          </button>
                        {/if}
                      </div>
                    {/if}
                  </div>
                </div>
              </div>

            <!-- Provider Accounts List -->
            {#if !isCollapsed}
              {@const subQ = (groupSearch[group.key] || '').toLowerCase().trim()}
              {@const matchedConns = subQ 
                ? group.connections.filter(c => (c.name || '').toLowerCase().includes(subQ) || (c.api_key || '').toLowerCase().includes(subQ) || (c.pool_id || '').toLowerCase().includes(subQ))
                : group.connections}
              {@const limit = getGroupLimit(group.key)}
              {@const visibleConns = matchedConns.slice(0, limit)}
              <div class="conn-group-body" id={`connection-group-${group.key}`}>
                {#if group.connections.length > 15}
                  <div class="group-subtoolbar">
                    <div class="group-subsearch-wrap">
                      <Search size={13} class="conn-search-icon" />
                      <input
                        class="input-field group-subsearch-input"
                        placeholder="Filter keys in {group.label} (name, key, pool)..."
                        aria-label="Filter accounts in {group.label}"
                        bind:value={groupSearch[group.key]}
                      />
                      {#if groupSearch[group.key]}
                        <button class="conn-search-clear" onclick={() => groupSearch[group.key] = ''} aria-label="Clear">
                          <X size={11} />
                        </button>
                      {/if}
                    </div>
                    <span class="group-subtoolbar-count">
                      {matchedConns.length} of {group.connections.length} accounts
                    </span>
                  </div>
                {/if}

                {#each visibleConns as conn (conn.id)}
                  <div class="conn-row" class:conn-inactive={!conn.is_active}>
                    {#if bulkMode}
                      <label class="conn-select" title="Select {conn.name}">
                        <input type="checkbox" aria-label={`Select ${conn.name}`} checked={selectedConnectionIds.has(conn.id)} onchange={() => toggleConnectionSelection(conn.id)} />
                      </label>
                    {/if}
                    <div class="conn-row-main">
                      <span class="conn-status-dot" class:active={conn.is_active} title={conn.is_active ? 'Active' : 'Inactive'}></span>
                      <span class="conn-row-name" title={conn.name}>{conn.name}</span>
                      <span class="badge conn-priority-badge" title="Routing priority {conn.priority}">P{conn.priority}</span>
                      {#if conn.pool_id}
                        <span class="badge conn-pool-badge" title="Pool: {conn.pool_id}">{conn.pool_id}</span>
                      {/if}
                    </div>

                    <div class="conn-row-meta">
                      {#if conn.api_key}
                        <div class="conn-key-pill" title="API key stored (masked for security)">
                          <span class="conn-key-text">{maskKey(conn.api_key)}</span>
                        </div>
                      {:else if conn.oauth_provider}
                        <a
                          class="conn-card-oauth"
                          href="/dashboard/oauth-ide"
                          title="Managed by OAuth Providers — open the lab to re-authenticate or wire it"
                        >
                          <Sparkles size={11} /> OAuth · {oauthProviderLabel(conn.oauth_provider)}
                        </a>
                      {/if}

                      {#if balances[conn.id]?.rate_windows?.length}
                        {@const sev = limitSeverity(balances[conn.id])}
                        <button
                          class="conn-limit-chip"
                          class:limit-warn={sev === 'warn'}
                          class:limit-critical={sev === 'critical'}
                          onclick={() => expandedBalance = expandedBalance === conn.id ? null : conn.id}
                          title="Click for usage detail"
                        >
                          {#each balances[conn.id].rate_windows as win}
                            <span class="conn-limit-seg">{winLabel(win.name)} {Math.round(win.used)}/{Math.round(win.cap)}</span>
                          {/each}
                          {#if balances[conn.id].days_remaining > 0}
                            <span class="conn-limit-seg">⏳ {balances[conn.id].days_remaining}d left</span>
                          {/if}
                          <span class="conn-limit-chev" class:open={expandedBalance === conn.id}><ChevronDown size={11} /></span>
                        </button>
                      {:else if balances[conn.id]?.balance}
                        <span class="badge conn-balance-badge" title="Credit: {balances[conn.id].balance}">
                          💰 {balances[conn.id].balance}
                        </span>
                      {:else if balances[conn.id]?.rate_info}
                        <span class="badge conn-rate-badge" title={balances[conn.id].rate_info}>
                          ⚡ {balances[conn.id].rate_info}
                        </span>
                      {/if}

                      <button 
                        class="badge conn-card-models-btn" 
                        onclick={() => openModelsViewer(conn)}
                        title="Click to view {conn.models_count || 0} models"
                      >
                        <Cpu size={11} />
                        <span>{conn.models_count || 0} models</span>
                      </button>

                      {#if conn.subscription_ends_at}
                        {@const expDays = Math.ceil((new Date(conn.subscription_ends_at).getTime() - Date.now()) / 86400000)}
                        <span
                          class="badge"
                          class:conn-expiry-soon={expDays <= 7}
                          title="Subscription period ends {new Date(conn.subscription_ends_at).toLocaleDateString()} — {expDays} day(s) left. Spent first so the allowance is not wasted."
                        >
                          ⏳ {expDays}d
                        </span>
                      {/if}

                      {#if (conn.credit_limit_hits ?? 0) > 0}
                        <span
                          class="badge conn-credit-hits"
                          title="{conn.credit_limit_hits} refused request(s) for insufficient credits. The account is still active and in rotation — top it up or disable it yourself."
                        >
                          ⚠ {conn.credit_limit_hits} credit
                        </span>
                      {/if}

                      {#if conn.sync_error}
                        <span
                          class="badge conn-sync-error"
                          title="Model sync failed at {conn.sync_error_at || conn.last_sync_at || 'unknown time'}: {conn.sync_error}. No models were fetched, so this account serves nothing until a sync succeeds."
                        >
                          sync failed
                        </span>
                      {/if}
                    </div>

                    <!-- Explicit Test button & Active toggle per key -->
                    <div class="conn-row-actions">
                      {#if connTestStatus[conn.id]}
                        {@const st = connTestStatus[conn.id]}
                        <span 
                          class="badge test-status-badge" 
                          class:test-ok={st.ok} 
                          class:test-err={!st.ok}
                          title={st.ok ? `Latency: ${st.latency}ms` : st.error}
                        >
                          {#if st.ok}
                            <Check size={11} /> {st.latency ?? 0}ms
                          {:else}
                            <X size={11} /> FAIL
                          {/if}
                        </span>
                      {/if}

                      <button 
                        class="btn-secondary conn-action-btn conn-test-btn" 
                        onclick={() => testConn(conn.id)} 
                        disabled={testing === conn.id} 
                        title="Test this API key"
                      >
                        {#if testing === conn.id}
                          <span class="conn-spinner"></span>
                          <span>Testing...</span>
                        {:else}
                          <TestTube2 size={13} style="color: var(--color-primary);" />
                          <span>Test</span>
                        {/if}
                      </button>

                      <button 
                        class="btn-secondary conn-action-btn conn-toggle-btn" 
                        class:active={conn.is_active}
                        onclick={() => toggleActive(conn)} 
                        title={conn.is_active ? 'Click to deactivate' : 'Click to activate'}
                      >
                        {#if conn.is_active}
                          <ToggleRight size={16} style="color: var(--color-success);" />
                          <span style="color: var(--color-success); font-weight: 600;">Active</span>
                        {:else}
                          <ToggleLeft size={16} style="color: var(--color-fg-3);" />
                          <span style="color: var(--color-fg-3);">Off</span>
                        {/if}
                      </button>

                      <div class="kebab-menu-container" style="position: relative;">
                        <button class="btn-icon" onclick={() => { openMenuConnId = openMenuConnId === conn.id ? null : conn.id; }} aria-label="More">⋯</button>
                        {#if openMenuConnId === conn.id}
                          <div class="conn-dropdown">
                            <button class="conn-dropdown-item" onclick={() => { openMenuConnId = null; syncModels(conn.id); }}><RefreshCw size={13} /> Sync Models</button>
                            <button class="conn-dropdown-item" onclick={() => { openMenuConnId = null; openModelsViewer(conn); }}><Cpu size={13} /> View Models</button>
                            {#if conn.oauth_provider === 'antigravity' || conn.format === 'qoder' || conn.format === 'commandcode' || conn.format === 'openrouter' || conn.format === 'deepseek'}
                              <a class="conn-dropdown-item" href="/dashboard/quota" onclick={() => { openMenuConnId = null; }}><Layers size={13} /> View Quota & Limits</a>
                            {/if}
                            {#if !conn.pool_id}
                              <button class="conn-dropdown-item" onclick={() => { openMenuConnId = null; poolEditText = conn.pool_id || ''; editingPool = conn.id; }}><Layers size={13} /> Edit Pool</button>
                            {/if}
                            <div class="conn-dropdown-divider"></div>
                            <button class="conn-dropdown-item conn-dropdown-danger" onclick={() => { openMenuConnId = null; deleteConn(conn.id); }}><Trash2 size={13} /> Delete</button>
                          </div>
                        {/if}
                      </div>
                    </div>
                  </div>
                  {#if balances[conn.id]?.rate_windows?.length && expandedBalance === conn.id}
                    <div class="conn-balance-detail">
                      <div class="conn-balance-detail-header">
                        {#if balances[conn.id].balance}
                          <span class="conn-balance-credit">💰 {balances[conn.id].balance}</span>
                        {/if}
                        {#if balances[conn.id].plan_type}
                          <span class="conn-balance-plan">{balances[conn.id].plan_type}</span>
                        {/if}
                        {#if balances[conn.id].total_used}
                          <span class="conn-balance-reset">Used {balances[conn.id].total_used}</span>
                        {/if}
                        {#if balances[conn.id].billing_reset}
                          <span class="conn-balance-reset">📅 {balances[conn.id].days_remaining > 0 ? `${balances[conn.id].days_remaining} days left · ` : ''}{balances[conn.id].billing_reset}</span>
                        {/if}
                      </div>
                      <div class="conn-balance-windows">
                        {#each balances[conn.id].rate_windows as win}
                          <div class="conn-balance-window" class:exceeded={win.exceeded}>
                            <span class="conn-balance-window-label">{winLabel(win.name)}</span>
                            <div class="conn-balance-window-bar">
                              <div class="conn-balance-window-fill" style="width: {win.cap > 0 ? Math.min(100, (win.used / win.cap) * 100) : 0}%"></div>
                            </div>
                            <span class="conn-balance-window-text">{Math.round(win.used)}/{Math.round(win.cap)}</span>
                          </div>
                        {/each}
                      </div>
                      {#if balances[conn.id].usage}
                        <div class="conn-balance-usage">
                          {balances[conn.id].usage.total_requests} req · {fmtTokens(balances[conn.id].usage.total_tokens)} tok · {balances[conn.id].usage.success_rate.toFixed(0)}% ok
                        </div>
                      {/if}
                    </div>
                  {/if}
                {/each}

                {#if matchedConns.length > visibleConns.length}
                  <div class="group-pagination-bar">
                    <span>Showing {visibleConns.length} of {matchedConns.length} accounts in {group.label}</span>
                    <div class="group-pagination-actions">
                      <button class="btn-secondary" style="font-size: 11px; padding: 4px 12px;" onclick={() => loadMoreGroup(group.key, 50)}>
                        Load 50 More
                      </button>
                      <button class="btn-secondary" style="font-size: 11px; padding: 4px 12px;" onclick={() => showAllGroup(group.key, matchedConns.length)}>
                        Show All ({matchedConns.length})
                      </button>
                    </div>
                  </div>
                {/if}
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}

    <!-- Pool inline editing (shown when editingPool is set) -->
    {#if editingPool}
      <div style="margin-top: 12px; padding: 12px 16px; border: 1px solid var(--color-primary); border-radius: 10px; background: var(--color-bg-card); display: flex; align-items: center; gap: 8px; flex-wrap: wrap;">
        <Layers size={14} style="color: var(--color-primary); flex-shrink: 0;" />
        <span style="font-size: 12px; color: var(--color-fg-2);">Set pool for connection:</span>
        <input
          type="text"
          bind:value={poolEditText}
          placeholder="pool name"
          style="font-size: 12px; padding: 4px 8px; width: 120px; border: 1px solid var(--color-border); border-radius: 6px; font-family: var(--font-mono); background: var(--color-bg-body); color: var(--color-fg-0);"
          onkeydown={(e: KeyboardEvent) => {
            const conn = connections.find(c => c.id === editingPool);
            if (e.key === 'Enter' && conn) setPoolId(conn.id, poolEditText?.trim());
            if (e.key === 'Escape') editingPool = null;
          }}
        />
        {#if pools.length > 0}
          <select
            style="font-size: 11px; padding: 4px 6px; border: 1px solid var(--color-border); border-radius: 6px; font-family: var(--font-mono); background: var(--color-bg-body); color: var(--color-fg-0); cursor: pointer;"
            onchange={(e: Event) => {
              const conn = connections.find(c => c.id === editingPool);
              if (conn) poolEditText = (e.target as HTMLSelectElement).value;
            }}
          >
            <option value="">pick existing…</option>
            {#each pools as p}
              <option value={p.pool_id}>{p.pool_id}</option>
            {/each}
          </select>
        {/if}
        <button
          class="btn-primary"
          style="padding: 4px 10px; font-size: 11px;"
          onclick={() => {
            const conn = connections.find(c => c.id === editingPool);
            if (conn) setPoolId(conn.id, poolEditText?.trim());
          }}
        >
          <Check size={12} /> Save
        </button>
        <button class="btn-secondary" style="padding: 4px 10px; font-size: 11px;" onclick={() => editingPool = null}>
          Cancel
        </button>
      </div>
    {/if}
  {/if}

  <!-- Models Viewer Modal -->
  {#if viewingModelsOf}
    <div class="modal-root" style="z-index: 1100;">
      <button type="button" class="modal-backdrop" aria-label="Close models viewer" onclick={closeModelsViewer}></button>
      <div class="card modal-panel" role="dialog" aria-modal="true" aria-label="Models for {viewingModelsOf.name}" style="max-width: 720px; max-height: 85vh; padding: 0; display: flex; flex-direction: column; box-shadow: 0 25px 50px -12px rgba(0,0,0,0.5);">
        <!-- Header -->
        <div style="padding: 16px 20px; border-bottom: 1px solid var(--color-border); display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap;">
          <div class="flex items-center gap-3" style="min-width: 0; flex: 1;">
            <div style="width: 36px; height: 36px; border-radius: 8px; background: var(--color-primary-light); display: flex; align-items: center; justify-content: center; flex-shrink: 0;">
              <Cpu size={18} style="color: var(--color-primary);" />
            </div>
            <div style="min-width: 0; flex: 1;">
              <div style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); white-space: nowrap; overflow: hidden; text-overflow: ellipsis;">{viewingModelsOf.name}</div>
              <div style="font-size: 11px; color: var(--color-fg-3); font-family: var(--font-mono); white-space: nowrap; overflow: hidden; text-overflow: ellipsis;">{viewingModelsOf.base_url}</div>
            </div>
          </div>
          <div class="flex items-center gap-2">
            {#if bulkModelTestSummary}
              <span style="font-size: 11px; color: var(--color-fg-2); background: var(--color-bg-3); padding: 3px 10px; border-radius: 10px;" title="Queue progress">
                {bulkModelTestSummary}
              </span>
            {/if}
            {#if bulkModelTesting}
              <button
                class="btn-secondary flex items-center gap-1.5"
                style="padding: 6px 12px; font-size: 12px; color: var(--color-error); border-color: rgba(239,68,68,0.3);"
                onclick={stopBulkTesting}
                title="Hentikan antrian testing"
              >
                <X size={14} />
                Stop ({bulkCurrentIndex}/{bulkTotalCount})
              </button>
            {:else}
              <button
                class="btn-secondary flex items-center gap-1.5"
                style="padding: 6px 12px; font-size: 12px;"
                onclick={() => testAllModels(viewingModelsOf.id)}
                disabled={modelsLoading || !viewingModelsOf.is_active || modelsList.length === 0}
                title={modelsList.length === 0 ? 'No models to test' : 'Uji semua model satu per satu dalam antrian aman'}
              >
                <Zap size={14} />
                Test All (Queue)
              </button>
            {/if}
            <button
              class="btn-secondary flex items-center gap-1"
              style="padding: 6px 12px; font-size: 12px;"
              onclick={() => syncModelsInViewer(viewingModelsOf.id)}
              disabled={modelSyncing || !viewingModelsOf.is_active}
              title={!viewingModelsOf.is_active ? 'Connection must be active to sync' : 'Fetch latest models from upstream'}
            >
              <RefreshCw size={14} class={modelSyncing ? 'animate-spin' : ''} />
              {modelSyncing ? 'Syncing...' : 'Sync Now'}
            </button>
            <button onclick={closeModelsViewer} aria-label="Close dialog" style="all: unset; cursor: pointer; color: var(--color-fg-3); padding: 4px;" title="Close">
              <X size={18} />
            </button>
          </div>
        </div>

        <!-- Stats strip -->
        {#if modelsList.length > 0}
          <div style="display: grid; grid-template-columns: repeat(4, 1fr); gap: 1px; background: var(--color-border); border-bottom: 1px solid var(--color-border);">
            <div class="text-center" style="padding: 10px; background: var(--color-bg-card);">
              <div style="font-size: 10px; font-weight: 500; color: var(--color-fg-3); text-transform: uppercase; letter-spacing: 0.5px; margin-bottom: 2px;">Total</div>
              <div style="font-size: 16px; font-weight: 700; color: var(--color-fg-0); font-family: var(--font-mono);">{modelsStats.total}</div>
            </div>
            <div class="text-center" style="padding: 10px; background: var(--color-bg-card);">
              <div style="font-size: 10px; font-weight: 500; color: var(--color-fg-3); text-transform: uppercase; letter-spacing: 0.5px; margin-bottom: 2px;">Active</div>
              <div style="font-size: 16px; font-weight: 700; color: var(--color-success); font-family: var(--font-mono);">{modelsStats.active}</div>
            </div>
            <div class="text-center" style="padding: 10px; background: var(--color-bg-card);">
              <div style="font-size: 10px; font-weight: 500; color: var(--color-fg-3); text-transform: uppercase; letter-spacing: 0.5px; margin-bottom: 2px;">Inactive</div>
              <div style="font-size: 16px; font-weight: 700; color: var(--color-fg-3); font-family: var(--font-mono);">{modelsStats.inactive}</div>
            </div>
            <div class="text-center" style="padding: 10px; background: var(--color-bg-card);">
              <div style="font-size: 10px; font-weight: 500; color: var(--color-fg-3); text-transform: uppercase; letter-spacing: 0.5px; margin-bottom: 2px;">Providers</div>
              <div style="font-size: 16px; font-weight: 700; color: var(--color-info); font-family: var(--font-mono);">{modelsStats.owners}</div>
            </div>
          </div>
        {/if}

        <!-- Search bar -->
        <div style="padding: 12px 20px; border-bottom: 1px solid var(--color-border);">
          <div class="relative" style="position: relative;">
            <Search size={14} style="position: absolute; left: 10px; top: 50%; transform: translateY(-50%); color: var(--color-fg-3); pointer-events: none;" />
            <input
              class="input-field"
              placeholder="Search models (id, name, owner)..."
              aria-label="Search models"
              bind:value={modelsSearch}
              style="padding-left: 32px; font-size: 12px; padding-top: 7px; padding-bottom: 7px; width: 100%;"
            />
          </div>
        </div>

        <!-- Models list -->
        <div style="overflow-y: auto; flex: 1; padding: 4px 0;">
          {#if modelsLoading}
            <div class="flex justify-center" style="padding: 60px;">
              <Spinner />
            </div>
          {:else if modelsList.length === 0}
            <div style="padding: 50px 20px; text-align: center;">
              <Box size={32} style="color: var(--color-fg-3); opacity: 0.4; margin: 0 auto 12px;" />
              <div style="font-size: 14px; color: var(--color-fg-1); font-weight: 500;">No models discovered yet</div>
              <div style="font-size: 12px; color: var(--color-fg-3); margin-top: 6px; max-width: 320px; margin-left: auto; margin-right: auto;">
                {#if !viewingModelsOf.is_active}
                  Activate the connection first, then click <strong>Sync Now</strong> to discover models from the upstream API.
                {:else}
                  Click <strong>Sync Now</strong> to fetch models from <code style="background: var(--color-bg-3); padding: 1px 5px; border-radius: 3px; font-family: var(--font-mono);">{viewingModelsOf.base_url}/v1/models</code>
                {/if}
              </div>
              {#if viewingModelsOf.is_active}
                <button class="btn-primary" style="margin-top: 14px;" onclick={() => syncModelsInViewer(viewingModelsOf.id)} disabled={modelSyncing}>
                  <RefreshCw size={14} class={modelSyncing ? 'animate-spin' : ''} />
                  {modelSyncing ? 'Syncing...' : 'Sync Now'}
                </button>
              {/if}
            </div>
          {:else if filteredModels.length === 0}
            <div style="padding: 30px 20px; text-align: center;">
              <Search size={24} style="color: var(--color-fg-3); opacity: 0.5; margin: 0 auto 8px;" />
              <div style="font-size: 13px; color: var(--color-fg-2);">No models match "<strong>{modelsSearch}</strong>"</div>
              <button class="btn-secondary" style="margin-top: 10px; font-size: 11px; padding: 4px 10px;" onclick={() => modelsSearch = ''}>Clear search</button>
            </div>
          {:else}
            <div style="display: flex; flex-direction: column;">
              {#each filteredModels as model (model.id)}
                <div
                  class="model-row"
                  style="display: flex; align-items: center; gap: 12px; padding: 10px 20px; border-bottom: 1px solid var(--color-border-light); transition: background 0.1s;"
                >
                  <!-- Status dot -->
                  <div
                    style="width: 8px; height: 8px; border-radius: 50%; flex-shrink: 0; background: {model.is_active === 1 ? 'var(--color-success)' : 'var(--color-fg-3)'}; box-shadow: {model.is_active === 1 ? '0 0 6px rgba(16,185,129,0.5)' : 'none'};"
                    title={model.is_active === 1 ? 'Active' : 'Inactive'}
                  ></div>

                  <!-- Main: model name + routing id + meta -->
                  <div style="flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px;">
                    <div
                      style="display: flex; align-items: center; gap: 6px; min-width: 0;"
                    >
                      <span
                        style="font-size: 13px; color: var(--color-fg-0); font-weight: 600; white-space: normal; overflow-wrap: anywhere; word-break: break-word; line-height: 1.4;"
                        title={model.model_id}
                      >{model.model_name || model.model_id}</span>
                      {#if model.owned_by}
                        <span
                          style="flex-shrink: 0; font-size: 10px; color: var(--color-fg-2); background: var(--color-bg-3); padding: 1px 6px; border-radius: 4px; text-transform: lowercase;"
                          title="Owner"
                        >{model.owned_by}</span>
                      {/if}
                    </div>
                    {#if model.model_name && model.model_name !== model.model_id}
                      <div style="display: flex; align-items: center; gap: 6px; min-width: 0;">
                        <span style="flex-shrink: 0; font-size: 10px; font-weight: 600; color: var(--color-fg-3); text-transform: uppercase; letter-spacing: 0.4px;">Routing ID</span>
                        <span
                          style="font-family: var(--font-mono); font-size: 10px; color: var(--color-fg-2); white-space: normal; overflow-wrap: anywhere; word-break: break-word; line-height: 1.4;"
                          title={model.model_id}
                        >{model.model_id}</span>
                      </div>
                    {/if}
                    {#if model.discovered_at}
                      <div style="font-size: 10px; color: var(--color-fg-3);">{model.discovered_at}</div>
                    {/if}
                  </div>

                  <!-- Actions: test + toggle + copy -->
                  <div style="display: flex; align-items: center; gap: 6px; flex-shrink: 0;">
                    <!-- Per-model test button + status badge -->
                    {#if modelTestState[model.model_id]?.status === 'testing'}
                      <button disabled style="all: unset; display: inline-flex; align-items: center; gap: 4px; padding: 5px 9px; border-radius: 6px; font-size: 11px; color: var(--color-primary); background: rgba(59,130,246,0.1); cursor: default;">
                        <RefreshCw size={12} class="animate-spin" /> Testing…
                      </button>
                    {:else if modelTestState[model.model_id]?.status === 'queued'}
                      <span
                        style="display: inline-flex; align-items: center; gap: 4px; font-size: 10px; color: var(--color-fg-3); background: var(--color-bg-3); padding: 3px 8px; border-radius: 10px;"
                        title="Dalam antrian menunggu giliran"
                      >
                        ⏳ Queued
                      </span>
                    {:else if modelTestState[model.model_id]}
                      <span
                        style="display: inline-flex; align-items: center; gap: 4px; font-size: 10px; font-weight: 600; padding: 3px 8px; border-radius: 10px;
                          {modelTestState[model.model_id].status === 'ok' ? 'color: var(--color-success); background: rgba(16,185,129,0.1);' : ''}
                          {modelTestState[model.model_id].status === 'model_not_found' ? 'color: var(--color-error); background: rgba(239,68,68,0.1);' : ''}
                          {modelTestState[model.model_id].status === 'auth_error' ? 'color: var(--color-warning); background: rgba(245,158,11,0.1);' : ''}
                          {modelTestState[model.model_id].status === 'rate_limited' ? 'color: var(--color-warning); background: rgba(245,158,11,0.1);' : ''}
                          {['ok','model_not_found','auth_error','rate_limited'].includes(modelTestState[model.model_id].status) ? '' : 'color: var(--color-fg-3); background: var(--color-bg-3);'}"
                        title={modelTestState[model.model_id].message || modelTestState[model.model_id].status}
                      >
                        {modelTestState[model.model_id].status === 'ok' ? `✓ ${modelTestState[model.model_id].latency_ms ?? ''}ms` : (modelTestState[model.model_id].status === 'model_not_found' ? '✗ 404' : modelTestState[model.model_id].status === 'auth_error' ? '✗ auth' : modelTestState[model.model_id].status === 'rate_limited' ? '⏱ 429' : '✗')}
                      </span>
                    {/if}
                    <button
                      onclick={() => testModel(viewingModelsOf.id, model)}
                      style="all: unset; display: inline-flex; align-items: center; gap: 4px; padding: 5px 9px; border-radius: 6px; cursor: pointer; font-size: 11px; color: var(--color-fg-2); background: var(--color-bg-3); transition: background 0.15s;"
                      onmouseenter={(e) => { e.currentTarget.style.background = 'var(--color-bg-2)'; }}
                      onmouseleave={(e) => { e.currentTarget.style.background = 'var(--color-bg-3)'; }}
                      title="Send a minimal chat request to verify this model is actually callable"
                    >
                      <Zap size={12} /> Test
                    </button>
                    {#if model.is_active === 1}
                      <span
                        style="display: inline-flex; align-items: center; gap: 4px; font-size: 10px; font-weight: 600; color: var(--color-success); background: rgba(16,185,129,0.1); padding: 2px 8px; border-radius: 10px;"
                      >
                        <span style="width: 5px; height: 5px; border-radius: 50%; background: var(--color-success);"></span>
                        active
                      </span>
                    {:else}
                      <span
                        style="display: inline-flex; align-items: center; gap: 4px; font-size: 10px; font-weight: 600; color: var(--color-fg-3); background: var(--color-bg-3); padding: 2px 8px; border-radius: 10px;"
                      >
                        inactive
                      </span>
                    {/if}
                    <button
                      onclick={() => toggleModelActive(viewingModelsOf.id, model.model_id, model.is_active)}
                      disabled={togglingModelId === model.model_id}
                      style="all: unset; display: inline-flex; align-items: center; gap: 4px; padding: 5px 9px; border-radius: 6px; cursor: pointer; font-size: 11px; color: {model.is_active === 1 ? 'var(--color-fg-2)' : 'var(--color-success)'}; background: {model.is_active === 1 ? 'var(--color-bg-3)' : 'rgba(16,185,129,0.1)'}; opacity: {togglingModelId === model.model_id ? 0.5 : 1}; transition: background 0.15s;"
                      title={model.is_active === 1 ? 'Deactivate this model' : 'Activate this model'}
                    >
                      {#if model.is_active === 1}
                        <EyeOff size={12} /> Off
                      {:else}
                        <Eye size={12} /> On
                      {/if}
                    </button>
                    <button
                      onclick={(e) => { e.stopPropagation(); copyModelId(model.model_id); }}
                      style="all: unset; display: flex; align-items: center; justify-content: center; width: 26px; height: 26px; border-radius: 6px; cursor: pointer; color: var(--color-fg-3); transition: all 0.15s;"
                      onmouseenter={(e) => { e.currentTarget.style.background = 'var(--color-bg-3)'; e.currentTarget.style.color = 'var(--color-fg-0)'; }}
                      onmouseleave={(e) => { e.currentTarget.style.background = 'transparent'; e.currentTarget.style.color = 'var(--color-fg-3)'; }}
                      title="Copy model ID"
                    >
                      <Copy size={12} />
                    </button>
                  </div>
                </div>
              {/each}
            </div>
          {/if}
        </div>

        <!-- Footer -->
        <div style="padding: 12px 20px; border-top: 1px solid var(--color-border); display: flex; justify-content: space-between; align-items: center; font-size: 11px; color: var(--color-fg-3);">
          <div>
            {#if !modelsLoading && modelsList.length > 0}
              Showing {filteredModels.length} of {modelsList.length} model(s){modelsSearch ? ` · filtered by "${modelsSearch}"` : ''}
            {:else if !modelsLoading}
              No models
            {:else}
              Loading...
            {/if}
          </div>
          <button class="btn-secondary" style="padding: 5px 12px; font-size: 11px;" onclick={closeModelsViewer}>Close</button>
        </div>
      </div>
    </div>
  {/if}

  <!-- Bulk Test Results & Action Modal -->
  {#if showBulkModal}
    <div class="modal-root" style="z-index: 1100;">
      <button type="button" class="modal-backdrop" aria-label="Close bulk results" onclick={() => { if (!bulkTesting && !bulkActing) showBulkModal = false; }}></button>
      <div class="card modal-panel" role="dialog" aria-modal="true" aria-label="Bulk test results" style="max-width: 680px; max-height: 85vh; padding: 0; display: flex; flex-direction: column; box-shadow: 0 25px 50px -12px rgba(0,0,0,0.5);">
        
        <!-- Header -->
        <div style="padding: 16px 20px; border-bottom: 1px solid var(--color-border); display: flex; align-items: center; justify-content: space-between;">
          <div style="display: flex; align-items: center; gap: 8px;">
            <Zap size={18} style="color: var(--color-primary);" />
            <h3 style="font-size: 15px; font-weight: 600; color: var(--color-fg-0); margin: 0;">
              Bulk Test: {bulkTargetName}
            </h3>
          </div>
          {#if !bulkTesting && !bulkActing}
            <button onclick={() => showBulkModal = false} aria-label="Close dialog" style="all: unset; cursor: pointer; color: var(--color-fg-3); padding: 4px;" title="Close">
              <X size={18} />
            </button>
          {/if}
        </div>

        <!-- Body -->
        <div style="padding: 20px; overflow-y: auto; flex: 1; display: flex; flex-direction: column; gap: 16px;">
          {#if bulkTesting}
            <div style="text-align: center; padding: 40px 20px;">
              <Spinner />
              <div style="font-size: 14px; font-weight: 600; color: var(--color-fg-0); margin-top: 14px;">
                Testing {bulkTargetName}...
              </div>
              <div style="font-size: 12px; color: var(--color-fg-3); margin-top: 4px;">
                Verifying accounts in parallel via Go worker pool.
              </div>
            </div>
          {:else if bulkResult}
            <!-- Summary Stats Cards -->
            <div style="display: grid; grid-template-columns: repeat(3, 1fr); gap: 12px;">
              <div class="card" style="padding: 12px; text-align: center; border-left: 3px solid var(--color-primary);">
                <div style="font-size: 22px; font-weight: 700; color: var(--color-fg-0);">{bulkResult.total}</div>
                <div style="font-size: 11px; color: var(--color-fg-3);">Total Tested</div>
              </div>
              <div class="card" style="padding: 12px; text-align: center; border-left: 3px solid var(--color-success);">
                <div style="font-size: 22px; font-weight: 700; color: var(--color-success);">{bulkResult.healthy}</div>
                <div style="font-size: 11px; color: var(--color-fg-3);">Healthy (OK)</div>
              </div>
              <div class="card" style="padding: 12px; text-align: center; border-left: 3px solid {bulkResult.failed > 0 ? 'var(--color-error)' : 'var(--color-border)'};">
                <div style="font-size: 22px; font-weight: 700; color: {bulkResult.failed > 0 ? 'var(--color-error)' : 'var(--color-fg-2)'};">{bulkResult.failed}</div>
                <div style="font-size: 11px; color: var(--color-fg-3);">Failed</div>
              </div>
            </div>

            <!-- Action Banner if Failed > 0 -->
            {#if bulkResult.failed > 0}
              <div style="background: rgba(239, 68, 68, 0.08); border: 1px solid rgba(239, 68, 68, 0.25); border-radius: 8px; padding: 14px; display: flex; flex-direction: column; gap: 10px;">
                <div style="display: flex; align-items: flex-start; gap: 8px; font-size: 13px; color: var(--color-error);">
                  <TriangleAlert size={18} style="flex-shrink: 0; margin-top: 2px;" />
                  <div>
                    <strong>{bulkResult.failed} connection(s) failed verification.</strong>
                    <div style="font-size: 12px; color: var(--color-fg-2); margin-top: 2px;">
                      Pilih tindakan untuk akun/kunci yang bermasalah:
                    </div>
                  </div>
                </div>

                <div style="display: flex; gap: 8px; flex-wrap: wrap; margin-top: 4px;">
                  <button 
                    class="btn-danger flex items-center gap-1.5" 
                    style="padding: 6px 14px; font-size: 12px; background: var(--color-error); color: white; border: none; border-radius: 6px; cursor: pointer;"
                    onclick={purgeFailedConnections} 
                    disabled={bulkActing}
                  >
                    {#if bulkActing}<Spinner />{:else}<Trash2 size={14} /> Hapus Akun Error ({bulkResult.failed}){/if}
                  </button>
                  <button 
                    class="btn-secondary flex items-center gap-1.5" 
                    style="padding: 6px 14px; font-size: 12px;"
                    onclick={disableFailedConnections} 
                    disabled={bulkActing}
                  >
                    {#if bulkActing}<Spinner />{:else}<ToggleLeft size={14} /> Nonaktifkan Akun Error ({bulkResult.failed}){/if}
                  </button>
                </div>
              </div>
            {:else}
              <div style="background: rgba(34, 197, 94, 0.08); border: 1px solid rgba(34, 197, 94, 0.25); border-radius: 8px; padding: 14px; display: flex; align-items: center; gap: 8px; font-size: 13px; color: var(--color-success);">
                <CheckCircle2 size={18} />
                <span>Semua {bulkResult.total} koneksi terverifikasi sehat dan aktif!</span>
              </div>
            {/if}

            <!-- Details List -->
            {#if bulkResult.results?.length > 0}
              <div style="font-size: 12px; font-weight: 600; color: var(--color-fg-1); margin-top: 4px;">
                Hasil Detail:
              </div>
              <div style="border: 1px solid var(--color-border); border-radius: 8px; max-height: 250px; overflow-y: auto;">
                <table style="width: 100%; border-collapse: collapse; font-size: 11px;">
                  <thead style="background: var(--color-bg-body); position: sticky; top: 0; z-index: 2;">
                    <tr>
                      <th style="padding: 6px 10px; text-align: left;">Name</th>
                      <th style="padding: 6px 10px; text-align: left;">Status</th>
                      <th style="padding: 6px 10px; text-align: left;">Latency</th>
                      <th style="padding: 6px 10px; text-align: left;">Details</th>
                    </tr>
                  </thead>
                  <tbody>
                    {#each bulkResult.results as r}
                      <tr style="border-top: 1px solid var(--color-border); background: {r.status === 'error' ? 'rgba(239, 68, 68, 0.04)' : 'transparent'};">
                        <td style="padding: 6px 10px; font-weight: 500;">{r.name}</td>
                        <td style="padding: 6px 10px;">
                          <span class="badge" style="background: {r.status === 'ok' ? 'rgba(34, 197, 94, 0.12)' : 'rgba(239, 68, 68, 0.12)'}; color: {r.status === 'ok' ? 'var(--color-success)' : 'var(--color-error)'}; font-size: 10px;">
                            {r.status === 'ok' ? 'OK' : (r.error_code ? 'HTTP ' + r.error_code : 'FAIL')}
                          </span>
                        </td>
                        <td style="padding: 6px 10px; color: var(--color-fg-3); font-family: var(--font-mono);">{r.latency_ms}ms</td>
                        <td style="padding: 6px 10px; color: {r.status === 'ok' ? 'var(--color-fg-2)' : 'var(--color-error)'}; max-width: 250px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;">
                          {r.status === 'ok' ? (r.models_count ? r.models_count + ' models' : 'reachable') : (r.error || 'failed')}
                        </td>
                      </tr>
                    {/each}
                  </tbody>
                </table>
              </div>
            {/if}
          {/if}
        </div>

        <!-- Footer -->
        <div style="padding: 12px 20px; border-top: 1px solid var(--color-border); display: flex; justify-content: flex-end;">
          <button 
            class="btn-secondary" 
            style="padding: 6px 16px; font-size: 12px;"
            onclick={() => showBulkModal = false} 
            disabled={bulkTesting || bulkActing}
          >
            Tutup
          </button>
        </div>

      </div>
    </div>
  {/if}
</div>

<style>
  .conn-header {
    display: flex;
    align-items: flex-start;
    gap: 14px;
    flex-wrap: wrap;
    margin: 8px 0 20px;
  }
  .conn-header-icon {
    width: 44px;
    height: 44px;
    border-radius: 12px;
    background: var(--color-primary-light);
    color: var(--color-primary);
    display: flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
  }
  .conn-header-text {
    flex: 1;
    min-width: 0;
  }
  .conn-header-text h1 {
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    margin: 0;
    color: var(--color-fg-0);
    font-size: 20px;
    font-weight: 700;
    letter-spacing: -0.3px;
  }
  .conn-header-text p {
    margin: 4px 0 0;
    color: var(--color-fg-3);
    font-size: 13px;
  }
  .conn-header-pill {
    font-size: 10px;
    font-weight: 650;
    padding: 3px 8px;
    border-radius: 999px;
    border: 1px solid rgba(5, 150, 105, 0.25);
    background: var(--color-success-light);
    color: var(--color-success);
  }
  .conn-header-actions {
    margin-left: auto;
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    justify-content: flex-end;
  }
  .conn-updated {
    font-size: 11px;
    color: var(--color-fg-3);
    white-space: nowrap;
  }
  .conn-guide-link {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    color: var(--color-primary);
    font-size: 12px;
    font-weight: 650;
    text-decoration: none;
    white-space: nowrap;
  }
  .oauth-lab-card {
    padding: 16px 20px;
    border-color: rgba(139, 92, 246, 0.28);
  }
  .oauth-preset-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
    gap: 10px;
  }
  .oauth-preset-tile {
    border: 1px solid var(--color-border);
    border-radius: 10px;
    padding: 10px 12px;
  }
  .oauth-tile-actions {
    display: flex;
    gap: 6px;
    margin-top: 10px;
  }

  .preset-card {
    display: flex; align-items: center; gap: 10px;
    background: var(--color-bg-card);
    border: 1px solid var(--color-border);
    border-radius: 10px;
    transition: border-color 0.15s, transform 0.1s, box-shadow 0.15s;
    position: relative;
    min-height: 50px;
  }
  .preset-card:hover {
    border-color: var(--color-primary);
    box-shadow: 0 2px 8px rgba(59,130,246,0.12);
  }

  /* Bounce highlight on Test button when clicked */
  .bounce-highlight {
    animation: bounceFlash 0.6s ease-out;
  }
  @keyframes bounceFlash {
    0%   { transform: scale(1);    box-shadow: 0 0 0 0 rgba(59,130,246,0.6); }
    30%  { transform: scale(1.08); box-shadow: 0 0 0 10px rgba(59,130,246,0); }
    60%  { transform: scale(0.97); box-shadow: 0 0 0 6px rgba(59,130,246,0); }
    100% { transform: scale(1);    box-shadow: 0 0 0 0 rgba(59,130,246,0); }
  }
  /* Connections toolbar */
  .conn-toolbar {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 14px 18px;
    margin-bottom: 20px;
    background: var(--color-bg-card);
    border: 1px solid var(--color-border);
    border-radius: 12px;
    flex-wrap: wrap;
    position: sticky;
    top: calc(var(--header-h) + 8px);
    z-index: 20;
    box-shadow: var(--shadow-sm);
  }
  .add-menu { right: 0; min-width: 205px; z-index: 30; }
  .bulk-selection-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    margin: -8px 0 12px;
    padding: 8px 12px;
    border: 1px solid var(--color-primary);
    border-radius: 10px;
    background: var(--color-primary-light);
  }
  .conn-select { display: inline-flex; align-items: center; padding: 4px; }
  .conn-toolbar-left {
    display: flex;
    align-items: center;
    gap: 12px;
    flex-shrink: 0;
    flex-wrap: wrap;
  }
  .conn-filter-chips {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-wrap: wrap;
  }
  .filter-chip {
    all: unset;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 11px;
    font-weight: 500;
    color: var(--color-fg-2);
    padding: 3px 8px;
    border-radius: 6px;
    border: 1px solid var(--color-border);
    background: var(--color-bg-body);
    cursor: pointer;
    transition: all 0.15s ease;
  }
  .filter-chip:hover {
    border-color: var(--color-border-hover);
    color: var(--color-fg-0);
  }
  .filter-chip.active {
    background: var(--color-primary-light);
    border-color: var(--color-primary);
    color: var(--color-primary);
    font-weight: 600;
  }
  .status-dot-sm {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    display: inline-block;
  }
  .status-dot-sm.active {
    background: var(--color-success);
    box-shadow: 0 0 6px rgba(34,197,94,0.4);
  }
  .status-dot-sm.inactive {
    background: var(--color-fg-3);
  }
  .chip-count {
    font-size: 10px;
    opacity: 0.8;
    font-family: var(--font-mono);
  }
  .conn-toolbar-title {
    font-size: 17px;
    font-weight: 700;
    color: var(--color-fg-0);
    margin: 0;
    white-space: nowrap;
  }
  .conn-toolbar-count {
    font-size: 11px;
    font-weight: 600;
    color: var(--color-primary);
    background: var(--color-primary-light);
    padding: 2px 7px;
    border-radius: 10px;
    font-family: var(--font-mono);
  }
  .conn-toolbar-center {
    flex: 1;
    min-width: 180px;
    max-width: 360px;
  }
  .conn-search-wrap {
    position: relative;
    display: flex;
    align-items: center;
  }
  .conn-search-wrap :global(.conn-search-icon) {
    position: absolute;
    left: 10px;
    color: var(--color-fg-3);
    pointer-events: none;
  }
  .conn-search-input {
    padding-left: 32px !important;
    padding-right: 28px !important;
    font-size: 13px !important;
    width: 100%;
  }
  .conn-search-clear {
    all: unset;
    position: absolute;
    right: 8px;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 18px;
    height: 18px;
    border-radius: 50%;
    cursor: pointer;
    color: var(--color-fg-3);
    transition: background 0.1s;
  }
  .conn-search-clear:hover {
    background: var(--color-bg-sidebar-hover);
    color: var(--color-fg-0);
  }
  .conn-toolbar-right {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }
  .conn-toolbar-btn {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 7px 12px;
    font-size: 13px;
    white-space: nowrap;
  }
  .conn-toolbar-btn-label {
    display: inline;
  }

  /* Connection cards grid + groups */
  .conn-groups {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .conn-group-single {
    border: 1px solid var(--color-border);
    border-radius: 10px;
    overflow: hidden;
  }
  .conn-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 10px 16px;
    background: var(--color-bg-card);
    border-bottom: 1px solid var(--color-border-light);
    transition: background 0.1s ease;
    flex-wrap: wrap;
  }
  .conn-row:last-child {
    border-bottom: none;
  }
  .conn-row:hover {
    background: var(--color-bg-sidebar-hover);
  }
  .conn-row.conn-inactive {
    opacity: 0.65;
  }
  .conn-row.conn-inactive:hover {
    opacity: 1;
  }
  .conn-row-main {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 180px;
    flex: 1;
  }
  .conn-row-name {
    font-size: 13px;
    font-weight: 600;
    color: var(--color-fg-0);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .conn-priority-badge {
    font-size: 10px;
    font-weight: 700;
    padding: 1px 6px;
    border-radius: 4px;
    background: var(--color-bg-body);
    border: 1px solid var(--color-border);
    color: var(--color-fg-3);
  }
  .conn-row-meta {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .conn-row-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    flex-shrink: 0;
  }
  .btn-icon {
    all: unset;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 28px;
    height: 28px;
    border-radius: 6px;
    background: var(--color-bg-body);
    border: 1px solid var(--color-border);
    color: var(--color-fg-2);
    cursor: pointer;
    transition: all 0.15s ease;
  }
  .btn-icon:hover {
    background: var(--color-bg-hover);
    color: var(--color-fg-0);
    border-color: var(--color-border-hover);
  }
  .conn-test-btn {
    padding: 3px 8px !important;
    font-size: 11px !important;
    font-weight: 500;
    gap: 4px;
    height: 26px;
  }
  .conn-toggle-btn {
    padding: 2px 7px !important;
    font-size: 11px !important;
    gap: 4px;
    height: 26px;
    background: var(--color-bg-body) !important;
  }
  .test-status-badge {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 10px;
    font-family: var(--font-mono);
    font-weight: 600;
    padding: 2px 6px;
    border-radius: 4px;
  }
  .test-status-badge.test-ok {
    background: rgba(34, 197, 94, 0.12);
    color: var(--color-success);
    border: 1px solid rgba(34, 197, 94, 0.25);
  }
  .test-status-badge.test-err {
    background: rgba(239, 68, 68, 0.12);
    color: var(--color-error);
    border: 1px solid rgba(239, 68, 68, 0.25);
    max-width: 140px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .group-title-col {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }
  .group-title-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .conn-group-suburl {
    font-size: 11px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    max-width: 320px;
  }
  .group-actions-menu-container {
    position: relative;
  }
  .stats-strip {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
    gap: 1px;
    background: var(--color-border);
    border-radius: 12px;
    overflow: hidden;
    margin-bottom: 16px;
  }
  .stat-cell {
    background: var(--color-bg-card);
    padding: 14px 16px;
    text-align: center;
  }
  .stat-value {
    font-size: 22px;
    font-weight: 700;
    font-family: var(--font-mono);
  }
  .stat-value.neutral {
    color: var(--color-fg-0);
  }
  .stat-value.ready {
    color: var(--color-primary);
  }
  .stat-value.ok {
    color: var(--color-success);
  }
  .stat-value.warn {
    color: var(--color-warning);
  }
  .stat-label {
    font-size: 10px;
    font-weight: 600;
    color: var(--color-fg-3);
    letter-spacing: 0.5px;
    margin-top: 2px;
    text-transform: uppercase;
  }
  .oauth-banner {
    border: 1px solid rgba(59, 91, 219, 0.22);
    background: linear-gradient(120deg, var(--color-primary-light), var(--color-bg-card) 70%);
    border-radius: 12px;
    padding: 14px 16px;
    margin-bottom: 16px;
  }
  .oauth-banner-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    flex-wrap: wrap;
    margin-bottom: 10px;
  }
  .oauth-banner-title {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    color: var(--color-fg-0);
    font-size: 13px;
  }
  .oauth-banner-title :global(svg) {
    color: var(--color-primary);
  }
  .lab-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 10px;
    font-weight: 650;
    padding: 2px 7px;
    border-radius: 999px;
    background: var(--color-bg-card);
    border: 1px solid var(--color-border);
    color: var(--color-fg-2);
  }
  .oauth-banner-count {
    font-size: 11px;
    color: var(--color-fg-3);
    font-weight: 600;
  }
  .oauth-banner-list {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }
  .oauth-banner-item {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 8px 10px;
    border: 1px solid var(--color-border);
    background: var(--color-bg-card);
    border-radius: 9px;
    min-width: 220px;
  }
  .oauth-brand-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    flex-shrink: 0;
  }
  .oauth-banner-item-main {
    display: flex;
    flex-direction: column;
    gap: 1px;
    flex: 1;
    min-width: 0;
  }
  .oauth-banner-item-main strong {
    font-size: 12px;
    color: var(--color-fg-0);
  }
  .oauth-banner-sub {
    font-size: 10.5px;
    color: var(--color-fg-3);
  }
  .oauth-banner-accounts {
    color: var(--color-fg-1);
    font-weight: 650;
  }
  .wire-chip {
    display: inline-flex;
    align-items: center;
    padding: 3px 8px;
    border-radius: 999px;
    border: 1px solid var(--color-border);
    background: var(--color-bg-hover);
    color: var(--color-fg-3);
    font-size: 10px;
    font-weight: 700;
    white-space: nowrap;
  }
  .wire-chip.healthy {
    border-color: rgba(34, 197, 94, 0.3);
    background: rgba(34, 197, 94, 0.1);
    color: #15803d;
  }
  .wire-chip.error {
    border-color: rgba(245, 158, 11, 0.35);
    background: rgba(245, 158, 11, 0.1);
    color: #b45309;
  }
  .conn-help {
    margin: -6px 0 14px;
    font-size: 11.5px;
    color: var(--color-fg-3);
  }
  .conn-help a {
    color: var(--color-primary);
    font-weight: 600;
  }
  .modal-root {
    position: fixed;
    inset: 0;
    z-index: 1000;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
  }
  .modal-backdrop {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    border: 0;
    padding: 0;
    background: rgba(0, 0, 0, 0.5);
    backdrop-filter: blur(2px);
    cursor: default;
  }
  .modal-panel {
    position: relative;
    z-index: 1;
    width: 92%;
  }
  .empty-steps {
    display: grid;
    gap: 10px;
    max-width: 520px;
    margin: 0 auto;
    text-align: left;
  }
  .empty-step {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    padding: 12px 14px;
    border: 1px solid var(--color-border);
    border-radius: 10px;
    background: var(--color-bg-body);
  }
  .empty-step-num {
    width: 24px;
    height: 24px;
    border-radius: 50%;
    display: grid;
    place-items: center;
    flex-shrink: 0;
    font-size: 11px;
    font-weight: 700;
    background: var(--color-primary-light);
    color: var(--color-primary);
  }
  .empty-step strong {
    font-size: 12.5px;
    color: var(--color-fg-0);
  }
  .empty-step p {
    margin: 2px 0 0;
    font-size: 11.5px;
    line-height: 1.45;
    color: var(--color-fg-2);
  }
  .empty-foot {
    margin: 16px 0 0;
    font-size: 11px;
    color: var(--color-fg-3);
  }
  .empty-foot a {
    color: var(--color-primary);
    font-weight: 600;
  }
  .form-subtitle {
    margin: 2px 0 0;
    font-size: 11.5px;
    color: var(--color-fg-3);
  }
  .guided-provider {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 10px 12px;
    margin-bottom: 14px;
    border: 1px solid var(--color-border);
    border-radius: 10px;
    background: var(--color-bg-body);
  }
  .guided-provider-icon {
    border-radius: 5px;
    flex-shrink: 0;
  }
  .guided-provider-meta {
    display: flex;
    flex-direction: column;
    gap: 1px;
    min-width: 0;
    flex: 1;
  }
  .guided-provider-meta strong {
    font-size: 12.5px;
    color: var(--color-fg-0);
  }
  .guided-provider-meta code {
    font-size: 10.5px;
    color: var(--color-fg-3);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .field-help {
    display: inline-block;
    margin-top: 4px;
    font-size: 10.5px;
    color: var(--color-primary);
    text-decoration: none;
  }
  .field-help:hover {
    text-decoration: underline;
  }
  .advanced-toggle {
    all: unset;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 11px;
    font-weight: 600;
    color: var(--color-fg-2);
  }
  .advanced-toggle:hover {
    color: var(--color-primary);
  }
  .provider-note {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    margin-top: 12px;
    padding: 9px 12px;
    border-radius: 9px;
    border: 1px dashed var(--color-border);
    background: var(--color-bg-body);
    font-size: 11px;
    color: var(--color-fg-2);
  }
  .provider-note a {
    color: var(--color-primary);
    font-weight: 600;
    margin-left: auto;
  }
  .created-card {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    border-color: rgba(16, 185, 129, 0.35);
  }
  .created-icon {
    width: 30px;
    height: 30px;
    border-radius: 50%;
    display: grid;
    place-items: center;
    flex-shrink: 0;
    background: var(--color-success-light);
    color: var(--color-success);
  }
  .created-body {
    min-width: 0;
    flex: 1;
  }
  .created-body strong {
    font-size: 13px;
    color: var(--color-fg-0);
  }
  .created-body p {
    margin: 2px 0 0;
  }
  .created-actions {
    display: flex;
    flex-wrap: wrap;
    gap: 7px;
    margin-top: 9px;
  }
  .created-actions a {
    display: inline-flex;
    align-items: center;
    text-decoration: none;
  }
  .add-menu-primary {
    font-weight: 600;
    color: var(--color-primary);
  }
  .conn-grid {
    display: grid;
    grid-template-columns: 1fr;
    gap: 12px;
  }

  /* Provider group */
  .conn-group {
    border: 1px solid var(--color-border);
    border-radius: 12px;
    overflow: visible;
    background: var(--color-bg-card);
  }
  .conn-group-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    width: 100%;
    box-sizing: border-box;
    padding: 12px 16px;
    background: var(--color-bg-body);
    border-bottom: 1px solid var(--color-border);
    border-radius: 11px 11px 0 0;
    transition: background 0.1s;
    gap: 12px;
    flex-wrap: wrap;
  }
  .conn-group-toggle {
    all: unset;
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex: 1;
    min-width: 0;
    gap: 12px;
    flex-wrap: wrap;
    cursor: pointer;
    border-radius: 8px;
  }
  .conn-group-toggle:focus-visible {
    outline: 2px solid var(--color-primary);
    outline-offset: 2px;
  }
  .model-row:hover {
    background: var(--color-bg-3);
  }
  .conn-group-header:hover {
    background: var(--color-bg-sidebar-hover);
  }
  .conn-group.collapsed .conn-group-header {
    border-radius: 11px;
    border-bottom: 0;
  }
  .conn-group-header-left {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }
  .conn-group-header-right {
    display: flex;
    align-items: center;
    gap: 12px;
    flex-shrink: 0;
  }
  .conn-group-label {
    font-size: 14px;
    font-weight: 700;
    color: var(--color-fg-0);
  }
  .conn-group-count {
    font-size: 11px;
    color: var(--color-fg-3);
    background: var(--color-bg-card);
    padding: 2px 8px;
    border-radius: 10px;
    border: 1px solid var(--color-border);
  }
  .provider-header-favicon {
    width: 18px;
    height: 18px;
    border-radius: 4px;
    object-fit: contain;
    flex-shrink: 0;
  }
  .conn-card-favicon {
    width: 15px;
    height: 15px;
    border-radius: 3px;
    object-fit: contain;
    flex-shrink: 0;
    margin-right: 2px;
  }
  .conn-group-health-wrap {
    display: flex;
    align-items: center;
    gap: 6px;
    background: var(--color-bg-card);
    padding: 3px 8px;
    border-radius: 6px;
    border: 1px solid var(--color-border);
  }
  .conn-group-health-bar {
    width: 48px;
    height: 5px;
    background: var(--color-bg-body);
    border-radius: 3px;
    overflow: hidden;
  }
  .conn-group-health-fill {
    height: 100%;
    border-radius: 3px;
    transition: width 0.3s ease;
  }
  .conn-group-health-text {
    font-size: 10px;
    font-family: var(--font-mono);
    color: var(--color-fg-2);
    font-weight: 600;
  }
  .conn-group-header-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    margin-left: 4px;
    flex-shrink: 0;
  }
  .group-subtoolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    background: var(--color-bg-card);
    border-bottom: 1px solid var(--color-border);
  }
  .group-subsearch-wrap {
    position: relative;
    display: flex;
    align-items: center;
    flex: 1;
    max-width: 340px;
  }
  .group-subsearch-wrap :global(.conn-search-icon) {
    position: absolute;
    left: 8px;
    color: var(--color-fg-3);
    pointer-events: none;
  }
  .group-subsearch-input {
    padding-left: 28px !important;
    padding-right: 24px !important;
    padding-top: 4px !important;
    padding-bottom: 4px !important;
    font-size: 11px !important;
    height: 28px !important;
    width: 100%;
  }
  .group-subtoolbar-count {
    font-size: 11px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
  }
  .group-pagination-bar {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 10px 14px;
    background: var(--color-bg-card);
    border-top: 1px solid var(--color-border);
    font-size: 11px;
    color: var(--color-fg-3);
  }
  .group-pagination-actions {
    display: flex;
    gap: 6px;
  }
  .conn-key-pill {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    background: var(--color-bg-body);
    border: 1px solid var(--color-border);
    border-radius: 6px;
    padding: 2px 6px;
    max-width: fit-content;
  }
  .conn-key-text {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--color-fg-2);
  }
  .conn-key-copy-btn {
    all: unset;
    cursor: pointer;
    color: var(--color-fg-3);
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 1px;
    border-radius: 3px;
    transition: color 0.15s;
  }
  .conn-key-copy-btn:hover {
    color: var(--color-primary);
  }
  .conn-card-models-btn {
    all: unset;
    display: inline-flex;
    align-items: center;
    gap: 4px;
    cursor: pointer;
    font-size: 10px;
    font-family: var(--font-mono);
    padding: 2px 7px;
    border-radius: 5px;
    background: var(--color-bg-body);
    border: 1px solid var(--color-border);
    color: var(--color-fg-2);
    transition: all 0.15s ease;
  }
  .conn-card-models-btn:hover {
    border-color: var(--color-primary);
    color: var(--color-primary);
  }
  .conn-group-stat {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    color: var(--color-fg-2);
  }
  .conn-group-url {
    font-size: 10px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    max-width: 200px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .conn-group-stat-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--color-fg-3);
  }
  .conn-group-stat-dot.active {
    background: var(--color-success);
  }
  :global(.conn-group-chevron) {
    color: var(--color-fg-3);
    transition: transform 0.2s;
    flex-shrink: 0;
  }
  :global(.conn-group-chevron.rotated) {
    transform: rotate(90deg);
  }
  .conn-group-body {
    display: flex;
    flex-direction: column;
    gap: 1px;
    background: var(--color-border-light);
  }
  .conn-card-nested {
    border-radius: 0 !important;
    border: none !important;
    border-bottom: 1px solid var(--color-border-light) !important;
    box-shadow: none !important;
  }
  .conn-card-nested:hover {
    box-shadow: none !important;
    border-color: var(--color-border-light) !important;
  }
  .conn-card-nested:last-child {
    border-bottom: none !important;
  }
  .conn-card {
    padding: 16px !important;
    transition: border-color 0.15s, box-shadow 0.15s;
  }
  .conn-card:hover {
    border-color: var(--color-primary);
    box-shadow: 0 2px 12px rgba(59,130,246,0.08);
  }
  .conn-inactive {
    opacity: 0.65;
  }
  .conn-inactive:hover {
    opacity: 1;
  }

  /* Card header */
  .conn-card-header {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;
  }
  .conn-status-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--color-fg-3);
    flex-shrink: 0;
    transition: background 0.2s;
  }
  .conn-status-dot.active {
    background: var(--color-success);
    box-shadow: 0 0 6px rgba(16,185,129,0.4);
  }
  .conn-card-name {
    font-size: 14px;
    font-weight: 600;
    color: var(--color-fg-0);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    flex: 1;
    min-width: 0;
  }
  .conn-format-badge {
    font-size: 10px;
    padding: 2px 7px;
    background: var(--color-purple-light);
    color: var(--color-purple);
    flex-shrink: 0;
  }
  .conn-card-priority {
    font-size: 11px;
    font-weight: 600;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    flex-shrink: 0;
  }

  /* Card meta */
  .conn-card-meta {
    margin-bottom: 12px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .conn-card-key {
    font-size: 11px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .conn-card-oauth {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    font-weight: 600;
    color: var(--color-primary);
    text-decoration: none;
    padding: 2px 7px;
    border-radius: 999px;
    background: var(--color-primary-light);
    border: 1px solid rgba(59, 91, 219, 0.2);
  }
  .conn-card-meta-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .conn-card-url {
    font-size: 11px;
    color: var(--color-fg-2);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    max-width: 260px;
  }
  .conn-pool-badge {
    font-size: 10px;
    padding: 1px 6px;
    background: var(--color-primary-light);
    color: var(--color-primary);
    font-family: var(--font-mono);
    flex-shrink: 0;
  }
  .conn-balance-badge {
    font-size: 10px;
    padding: 1px 6px;
    background: rgba(16,185,129,0.1);
    color: var(--color-success);
    font-family: var(--font-mono);
    flex-shrink: 0;
    cursor: help;
  }
  .conn-limit-chip {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-size: 10px;
    font-family: var(--font-mono);
    padding: 2px 6px;
    border-radius: 5px;
    border: 1px solid rgba(16,185,129,0.35);
    background: rgba(16,185,129,0.08);
    color: var(--color-success);
    cursor: pointer;
    flex-shrink: 0;
    white-space: nowrap;
    transition: all 0.12s ease;
  }
  .conn-limit-chip:hover {
    background: rgba(16,185,129,0.14);
    border-color: rgba(16,185,129,0.5);
  }
  .conn-limit-chip .conn-limit-seg + .conn-limit-seg {
    margin-left: 2px;
  }
  .conn-limit-chip.limit-warn {
    border-color: rgba(245,158,11,0.4);
    background: rgba(245,158,11,0.1);
    color: #d97706;
  }
  .conn-limit-chip.limit-critical {
    border-color: rgba(239,68,68,0.4);
    background: rgba(239,68,68,0.1);
    color: var(--color-error, #ef4444);
  }
  .conn-limit-chip :global(svg) {
    transition: transform 0.12s ease;
  }
  .conn-limit-chev {
    display: inline-flex;
    align-items: center;
    transition: transform 0.12s ease;
  }
  .conn-limit-chev.open {
    transform: rotate(180deg);
  }
  .conn-rate-badge {
    font-size: 10px;
    padding: 1px 6px;
    background: rgba(245,158,11,0.1);
    color: #d97706;
    flex-shrink: 0;
    cursor: help;
    max-width: 180px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  /* ── Expiry rotation evidence ──
     Two badges that make the rotation legible: how long this account's paid
     period has left, and how many requests it has refused for credits. Amber/red
     only for the actionable case (<=7 days, or any refusal) so a healthy fleet
     stays visually quiet. */
  .conn-expiry-soon {
    background: rgba(239, 68, 68, 0.1);
    color: #dc2626;
  }
  .conn-credit-hits {
    font-size: 10px;
    padding: 1px 6px;
    background: rgba(245, 158, 11, 0.12);
    color: #b45309;
    flex-shrink: 0;
    cursor: help;
  }
  .conn-sync-error {
    font-size: 10px;
    padding: 1px 6px;
    background: rgba(239, 68, 68, 0.12);
    color: #dc2626;
    flex-shrink: 0;
    cursor: help;
  }
  /* ── Balance detail strip (CommandCode structured data) ── */
  .conn-balance-detail {
    flex-basis: 100%;
    width: 100%;
    margin-top: 8px;
    padding: 8px 10px;
    background: var(--color-bg-1);
    border: 1px solid var(--color-border);
    border-radius: 6px;
    font-size: 12px;
  }
  .conn-balance-detail-header {
    display: flex;
    align-items: center;
    gap: 10px;
    margin-bottom: 6px;
  }
  .conn-balance-credit {
    font-size: 14px;
    font-weight: 700;
    color: var(--color-success);
    font-family: var(--font-mono);
  }
  .conn-balance-plan {
    font-size: 10px;
    padding: 1px 6px;
    background: var(--color-bg-2);
    color: var(--color-fg-2);
    border-radius: 4px;
    text-transform: uppercase;
    letter-spacing: 0.5px;
  }
  .conn-balance-reset {
    font-size: 11px;
    color: var(--color-fg-3);
    margin-left: auto;
  }
  .conn-balance-windows {
    display: flex;
    gap: 12px;
    margin-bottom: 4px;
  }
  .conn-balance-window {
    display: flex;
    align-items: center;
    gap: 6px;
    flex: 1;
    min-width: 0;
  }
  .conn-balance-window.exceeded {
    opacity: 0.7;
  }
  .conn-balance-window-label {
    font-size: 11px;
    color: var(--color-fg-2);
    white-space: nowrap;
    min-width: 48px;
  }
  .conn-balance-window-bar {
    flex: 1;
    height: 4px;
    background: var(--color-bg-2);
    border-radius: 2px;
    overflow: hidden;
    min-width: 40px;
  }
  .conn-balance-window-fill {
    height: 100%;
    background: var(--color-success);
    border-radius: 2px;
    transition: width 0.3s ease;
  }
  .conn-balance-window.exceeded .conn-balance-window-fill {
    background: var(--color-error, #ef4444);
  }
  .conn-balance-window-text {
    font-size: 10px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    white-space: nowrap;
    min-width: 28px;
    text-align: right;
  }
  .conn-balance-usage {
    font-size: 10px;
    color: var(--color-fg-3);
    font-family: var(--font-mono);
    margin-top: 2px;
  }
  .conn-card-models {
    font-size: 11px;
    color: var(--color-fg-3);
    margin-left: auto;
    flex-shrink: 0;
  }

  /* Card actions row */
  .conn-card-actions {
    display: flex;
    align-items: center;
    gap: 6px;
    padding-top: 12px;
    border-top: 1px solid var(--color-border-light);
  }
  .conn-action-btn {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 5px 10px;
    font-size: 12px;
    white-space: nowrap;
  }
  .conn-kebab-btn {
    font-size: 14px;
    letter-spacing: 1px;
    padding: 5px 8px;
  }
  .conn-spinner {
    display: inline-block;
    width: 12px;
    height: 12px;
    border: 2px solid var(--color-border);
    border-top-color: var(--color-primary);
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }

  /* Dropdown */
  .conn-dropdown {
    position: absolute;
    right: 0;
    top: calc(100% + 4px);
    background: var(--color-bg-card);
    border: 1px solid var(--color-border);
    border-radius: 8px;
    box-shadow: 0 8px 24px rgba(0,0,0,0.15);
    min-width: 160px;
    z-index: 1150;
    padding: 4px;
    animation: fadeInScale 0.15s ease-out;
  }
  .conn-dropdown-item {
    all: unset;
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 8px 10px;
    width: 100%;
    box-sizing: border-box;
    cursor: pointer;
    font-size: 12px;
    color: var(--color-fg-1);
    border-radius: 4px;
    transition: background 0.1s;
  }
  .conn-dropdown-item:hover {
    background: var(--color-bg-sidebar-hover);
  }
  .conn-dropdown-danger {
    color: var(--color-error);
  }
  .conn-dropdown-danger:hover {
    background: rgba(239,68,68,0.08);
  }
  .conn-dropdown-divider {
    height: 1px;
    background: var(--color-border);
    margin: 4px 0;
  }

  /* Responsive */
  @media (max-width: 640px) {
    .conn-header-actions { flex-basis: 100%; justify-content: space-between; }
    .stats-strip { grid-template-columns: repeat(2, 1fr); }
    .stats-strip .stat-cell:last-child:nth-child(odd) { grid-column: span 2; }
    .oauth-banner-item { min-width: 100%; }
    .conn-group-header { flex-direction: column; align-items: stretch; gap: 8px; padding: 10px 12px; }
    .conn-group-toggle { flex: none; width: 100%; justify-content: space-between; gap: 8px; flex-wrap: nowrap; }
    .conn-group-header-left { flex: 1; min-width: 0; align-items: flex-start; }
    .conn-group-header-right { flex-shrink: 0; gap: 4px; }
    .conn-group-stat { display: none; }
    .conn-group-health-bar { display: none; }
    .conn-group-header-actions { width: 100%; justify-content: flex-end; margin-left: 0; }
    .conn-group-label { font-size: 13px; }
    .conn-toolbar {
      flex-direction: column;
      align-items: stretch;
      gap: 8px;
      padding: 12px 14px;
    }
    .conn-toolbar-left {
      justify-content: space-between;
    }
    .conn-toolbar-center {
      max-width: none;
    }
    .conn-toolbar-right {
      justify-content: flex-end;
      max-width: 100%;
      flex-wrap: wrap;
    }
    .filter-chip, .conn-toolbar-btn, .conn-action-btn, .bulk-selection-bar :global(button) {
      min-width: 44px;
      min-height: 44px;
    }
    .conn-action-btn {
      min-width: 44px;
      justify-content: center;
    }
    .conn-toolbar-btn-label {
      display: none;
    }
    .conn-card-actions {
      flex-wrap: wrap;
    }
    .conn-action-btn span:not(.conn-spinner) {
      display: none;
    }
    .conn-card-url {
      max-width: 160px;
    }
  }
</style>
