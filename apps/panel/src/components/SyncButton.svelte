<script lang="ts">
  import { onMount } from 'svelte'
  import { labels } from '../lib/labels'
  import { api } from '../lib/api'

  interface Props {
    revision?: number
    /** Day on screen; synced together with today and tomorrow. */
    date?: string | undefined
    /** Explicit days to sync (the several-days range). Wins over `date`. */
    dates?: string[] | undefined
    notify?: ((message: string, error?: boolean) => void) | undefined
    onsynced?: (() => void) | undefined
  }
  let { revision = 0, date, dates, notify, onsynced }: Props = $props()
  const rangeMode = $derived(!!dates && dates.length > 0)

  interface SyncStatus {
    enabled: boolean
    running: boolean
    intervalMinutes: number
    /** What the sync is doing right now ("Iniciando sesión en la tienda…"). */
    step?: string
    elapsedSeconds?: number
    canceled?: boolean
    at?: string
    error?: string
    result?: { kept: number, added: number, removed: number, perDate?: Record<string, number> }
  }

  let status = $state<SyncStatus | null>(null)
  let busy = $state(false)
  let stopping = $state(false)
  let now = $state(Date.now())
  let loadedAt = $state(Date.now())

  async function loadStatus () {
    try {
      status = await api<SyncStatus>('/api/panel/sync')
      loadedAt = Date.now()
    } catch {
      status = null
    }
  }

  async function sync (full = false) {
    if (busy || status?.running) return
    busy = true
    try {
      // The range syncs every day it covers; the single day goes with today
      // and tomorrow. The server runs the full export once per day and the
      // fast lookup afterwards; full forces the export again.
      const body = rangeMode ? { dates, full } : { date, full }
      status = await api<SyncStatus>('/api/panel/sync', { method: 'POST', body: JSON.stringify(body) })
      loadedAt = Date.now()
      if (status.canceled) {
        notify?.(labels.sync.canceled)
      } else if (full) {
        notify?.(labels.sync.doneFull.replace('{n}', String(status.result?.kept ?? 0)))
      } else if (rangeMode) {
        notify?.(labels.sync.doneRange.replace('{n}', String(status.result?.kept ?? 0)))
      } else {
        const count = date ? status.result?.perDate?.[date] : undefined
        notify?.(labels.sync.done.replace('{n}', String(count ?? status.result?.kept ?? 0)))
      }
    } catch (error) {
      notify?.((error as Error).message, true)
      await loadStatus()
    } finally {
      busy = false
      onsynced?.()
    }
  }

  // Stops the sync in flight: the server cancels it and every pending request
  // to the store dies with the context.
  async function stop () {
    if (stopping) return
    stopping = true
    try {
      await api('/api/panel/sync/cancel', { method: 'POST' })
      notify?.(labels.sync.canceled)
    } catch (error) {
      notify?.((error as Error).message, true)
    } finally {
      stopping = false
      await loadStatus()
      onsynced?.()
    }
  }

  function ago (at?: string) {
    if (!at) return labels.sync.never
    const minutes = Math.floor((now - Date.parse(at)) / 60000)
    if (minutes < 1) return labels.sync.justNow
    if (minutes < 60) return labels.sync.minutes.replace('{n}', String(minutes))
    return new Date(at).toLocaleTimeString('es-CO', { hour: '2-digit', minute: '2-digit' })
  }

  // The server reports whole seconds at each poll; the local clock fills the
  // gaps so the counter never looks frozen.
  const elapsed = $derived.by(() => {
    if (!status?.running) return 0
    const drift = Math.max(0, Math.floor((now - loadedAt) / 1000))
    return (status.elapsedSeconds ?? 0) + drift
  })

  $effect(() => {
    void revision
    void loadStatus()
  })

  onMount(() => {
    const clock = setInterval(() => (now = Date.now()), 1000)
    // Follow a sync started here or by the background loop, so the button and
    // the step stay current without a reload.
    const poll = setInterval(() => {
      if (status?.running) void loadStatus()
    }, 2000)
    return () => {
      clearInterval(clock)
      clearInterval(poll)
    }
  })
</script>

{#if status?.enabled}
  <div class="sync">
    <div class="sync-actions">
      <button class="btn btn-kraft btn-sm" onclick={() => sync()} disabled={busy || status.running} title={rangeMode ? labels.sync.hintRange : labels.sync.hint}>
        <svg class:spin={busy || status.running} viewBox="0 0 24 24"><path d="M20 11a8 8 0 0 0-14.6-4.5M4 4v4h4" /><path d="M4 13a8 8 0 0 0 14.6 4.5M20 20v-4h-4" /></svg>
        {busy || status.running ? labels.sync.running : labels.sync.button}
      </button>
      <button class="btn btn-ghost btn-sm" onclick={() => sync(true)} disabled={busy || status.running} title={labels.sync.fullHint}>
        {labels.sync.full}
      </button>
      {#if status.running}
        <button class="btn btn-ghost btn-sm btn-stop" onclick={stop} disabled={stopping}>
          {stopping ? labels.sync.stopping : labels.sync.stop}
        </button>
      {/if}
    </div>

    {#if status.running}
      <span class="sync-step" role="status">
        <span class="pulse" aria-hidden="true"></span>
        <span class="step-text">{status.step || labels.sync.running}</span>
        <span class="sync-meta">{labels.sync.elapsed.replace('{n}', String(elapsed))}</span>
      </span>
    {:else if status.error}
      <div class="sync-error" role="alert">
        <div class="error-text">
          <b>{labels.sync.failed}</b>
          <span>{status.error}</span>
        </div>
        <button class="btn btn-ghost btn-sm" onclick={() => sync()} disabled={busy}>{labels.sync.retry}</button>
      </div>
    {:else}
      <span class="sync-meta">
        {#if status.canceled}{labels.sync.canceled}{:else}{labels.sync.last} {ago(status.at)}{/if}
        {#if status.intervalMinutes > 0}· {labels.sync.every.replace('{n}', String(status.intervalMinutes))}{/if}
      </span>
    {/if}
  </div>
{/if}

<style>
  .sync {
    display: flex;
    align-items: center;
    gap: 10px;
    flex-wrap: wrap;
    min-width: 0;
    flex: 1 1 auto;
  }
  .sync-actions {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .sync-meta {
    font-size: 12px;
    color: var(--text-muted);
  }
  .sync-step {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    font-size: 12.5px;
    color: var(--text);
  }
  .step-text {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .pulse {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--accent);
    animation: pulse 1.1s ease-in-out infinite;
    flex: none;
  }
  .btn-stop {
    color: var(--danger);
    border-color: color-mix(in srgb, var(--danger) 40%, transparent);
  }
  .sync-error {
    display: flex;
    align-items: flex-start;
    gap: 10px;
    flex: 1 1 320px;
    min-width: 0;
    padding: 8px 10px;
    border: 1px solid color-mix(in srgb, var(--danger) 35%, transparent);
    background: color-mix(in srgb, var(--danger) 7%, transparent);
    border-radius: 9px;
  }
  .error-text {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
    font-size: 12.5px;
    color: var(--danger);
  }
  .error-text span {
    color: var(--text);
    overflow-wrap: anywhere;
  }
  .spin {
    animation: spin 0.9s linear infinite;
  }
  @keyframes spin {
    to { transform: rotate(360deg); }
  }
  @keyframes pulse {
    50% { opacity: 0.25; transform: scale(0.8); }
  }
</style>
