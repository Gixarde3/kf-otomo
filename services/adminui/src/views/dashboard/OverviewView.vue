<script setup lang="ts">
import {
  IonButton,
  IonContent,
  IonHeader,
  IonMenuButton,
  IonPage,
  IonSpinner,
  IonToolbar,
} from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { RouterLink, useRouter } from 'vue-router'

import { listReleaseHistory, type Release } from '@/api/config'
import {
  getOverview,
  getSeries,
  listMergedAudit,
  type MergedAuditEntry,
  type Overview,
  type ServiceOverview,
} from '@/api/dashboard'
import { describeFailure, type FailureMessage } from '@/api/messages'
import RateSparkline from '@/components/charts/RateSparkline.vue'
import {
  Breadcrumbs,
  ErrorPanel,
  PageHeader,
  Panel,
  StatTile,
  StatusDot,
  StatusIcon,
} from '@/components/ui'
import type { StatusKind } from '@/components/ui'
import { usePolling } from '@/composables/usePolling'
import {
  countHealth,
  groupServices,
  observabilitySummary,
  rowTraffic,
  serviceHealth,
  sumSeries,
} from '@/dashboard/overview'

/**
 * The overview answers one question fast: is anything wrong right now?
 *
 * Read top to bottom it goes from symptoms to causes. Player-facing numbers
 * first (online players, matches, auth), then the status line, then the game
 * services as one compact RED row each (rate, errors, duration) in request-flow
 * order, then the observability stack folded to a line, with the host's USE
 * numbers demoted to a small card: they are causes, not symptoms. The right
 * column holds what changed lately (audit, releases) and what is firing.
 *
 * Only numbers the Dashboard really reports are drawn. Online players comes from
 * the overview; "active matches" and "auth success rate" have no metric behind
 * them yet, so those tiles say "Not reported" rather than showing a made-up value.
 *
 * The page polls rather than streaming, and the poll is visibility-aware (see
 * `usePolling`). The slower context (sparklines, audit, releases) refreshes once
 * a minute, since it moves on that scale. A failed poll keeps the last picture and
 * shows the error above it. `degraded` is the service's own list of figures it
 * could not compute; when it is non-empty the page says so at the top.
 */

const overview = ref<Overview | null>(null)
const loading = ref(true)
const failure = ref<FailureMessage | null>(null)
const updatedAt = ref<number | null>(null)

const router = useRouter()

async function load(signal?: AbortSignal): Promise<void> {
  // Only the first load blanks the page with a spinner; a poll that fails keeps
  // the last picture and shows the error above it, and a poll that succeeds
  // does not flash the page every fifteen seconds.
  if (overview.value === null) loading.value = true
  failure.value = null
  try {
    overview.value = await getOverview(signal)
    updatedAt.value = Date.now()
    void refreshContextIfDue()
  } catch (error) {
    // A hide/unmount aborts the request; that is not a failure to report.
    if (signal?.aborted === true) return
    failure.value = describeFailure(error)
  } finally {
    loading.value = false
  }
}

function refresh(): void {
  contextAt = 0
  void load()
}

// Auto-starts on mount and stops (aborting any in-flight request) on unmount.
usePolling({ fn: (signal) => load(signal) })

/* ---- services ------------------------------------------------------------ */

const allServices = computed(() => overview.value?.services ?? [])
const groups = computed(() => groupServices(allServices.value))
const counts = computed(() => countHealth(allServices.value))
const observabilityOpen = ref(false)

/**
 * The route UI-4 adds for a service's own page. Until it exists the row is not
 * a link; the check is by path rather than by a name that is not defined yet.
 */
const serviceDetailRoute = computed(
  () =>
    router.getRoutes().find((candidate) => candidate.path === '/dashboard/services/:name') ?? null,
)

function serviceTo(name: string): string | null {
  const route = serviceDetailRoute.value
  if (route === null || typeof route.name !== 'string') return null
  return router.resolve({ name: route.name, params: { name } }).path
}

interface Row {
  service: ServiceOverview
  to: string | null
  health: StatusKind
  traffic: ReturnType<typeof rowTraffic>
}

function toRow(service: ServiceOverview): Row {
  return {
    service,
    to: serviceTo(service.name),
    health: serviceHealth(service),
    traffic: rowTraffic(service),
  }
}

const gameRows = computed(() => groups.value.game.map(toRow))
const observabilityRows = computed(() => groups.value.observability.map(toRow))
const observabilityLine = computed(() => observabilitySummary(groups.value.observability))

const VERSION_LIMIT = 10

function shortVersion(version: string): string {
  return version.length > VERSION_LIMIT ? version.slice(0, VERSION_LIMIT) : version
}

// The service names each card it could not compute ("host.disk",
// "services.p95_ms"); people read these, so they get words.
const DEGRADED_LABELS: Record<string, string> = {
  'host.cpu': 'CPU',
  'host.mem': 'memory',
  'host.memory': 'memory',
  'host.disk': 'disk',
  online_players: 'online players',
  alerts: 'alerts',
  'services.up': 'service status',
  'services.rps': 'request rates',
  'services.error_ratio': 'error rates',
  'services.p95_ms': 'latency',
  'services.version': 'versions',
}

const degradedText = computed(() =>
  (overview.value?.degraded ?? []).map((card) => DEGRADED_LABELS[card] ?? card).join(', '),
)

/* ---- player-facing and host figures -------------------------------------- */

const players = computed(() => overview.value?.onlinePlayers ?? null)

const hostMeters = computed(() => {
  const host = overview.value?.host
  return [
    { label: 'CPU', value: host?.cpuRatio ?? null },
    { label: 'Mem', value: host?.memRatio ?? null },
    { label: 'Disk', value: host?.diskRatio ?? null },
  ]
})

function percent(value: number | null): string {
  return value === null ? 'n/a' : `${Math.round(value * 100)}%`
}

function hostLevel(value: number | null): StatusKind | null {
  if (value === null) return null
  if (value >= 0.95) return 'danger'
  if (value >= 0.8) return 'warn'
  return 'ok'
}

/* ---- alerts -------------------------------------------------------------- */

const alerts = computed(() => overview.value?.alerts ?? [])

/** The panel is an assertive alert when anything in it is critical. */
const alertsCritical = computed(() => alerts.value.some((alert) => alert.severity === 'critical'))

/** A label the page knows how to paint; anything else is "other". */
function alertSeverity(severity: string): 'critical' | 'warning' | 'other' {
  if (severity === 'critical') return 'critical'
  if (severity === 'warning') return 'warning'
  return 'other'
}

function alertSummary(alert: { name: string; summary: string }): string {
  return alert.summary || alert.name
}

function relativeTime(from: string, current: number): string {
  const at = Date.parse(from)
  if (Number.isNaN(at)) return 'unknown'
  const seconds = Math.max(0, Math.round((current - at) / 1000))
  if (seconds < 5) return 'just now'
  if (seconds < 60) return `${seconds} s ago`
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return `${minutes} min ago`
  const hours = Math.floor(minutes / 60)
  if (hours < 48) return `${hours} h ago`
  return `${Math.floor(hours / 24)} d ago`
}

/* ---- context: sparklines, recent activity, recent releases ---------------- */

const CONTEXT_EVERY_MS = 60_000
const SPARK_WINDOW_S = 3600
const SPARK_STEP_S = 60
const RELEASE_CHANNELS = ['live', 'staging', 'dev'] as const

const sparks = ref<Record<string, (number | null)[]>>({})
const activity = ref<MergedAuditEntry[] | null>(null)
const activityFailed = ref(false)
const releases = ref<Release[] | null>(null)
const releasesFailed = ref(false)

let contextAt = 0
let alive = true

onBeforeUnmount(() => {
  alive = false
})

onMounted(() => {
  alive = true
})

async function loadSparks(): Promise<void> {
  const to = Math.floor(Date.now() / 1000)
  const from = to - SPARK_WINDOW_S
  const names = gameRows.value.filter((row) => row.service.rps !== null).map((r) => r.service.name)
  const entries = await Promise.all(
    names.map(async (name): Promise<[string, (number | null)[] | null]> => {
      try {
        const result = await getSeries(name, 'rps_by_status', { from, to, step: SPARK_STEP_S })
        return [name, sumSeries(result.series)]
      } catch {
        // A sparkline is decoration on a row that already states its numbers.
        return [name, null]
      }
    }),
  )
  if (!alive) return
  const next: Record<string, (number | null)[]> = {}
  for (const [name, values] of entries) if (values !== null) next[name] = values
  sparks.value = next
}

async function loadActivity(): Promise<void> {
  try {
    const page = await listMergedAudit()
    if (!alive) return
    activity.value = page.entries.slice(0, 5)
    activityFailed.value = false
  } catch {
    if (alive) activityFailed.value = true
  }
}

async function loadReleases(): Promise<void> {
  try {
    const pages = await Promise.all(
      RELEASE_CHANNELS.map((channel) => listReleaseHistory(channel, { limit: 3 })),
    )
    if (!alive) return
    releases.value = pages
      .flatMap((page) => page.releases)
      .sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))
      .slice(0, 5)
    releasesFailed.value = false
  } catch {
    if (alive) releasesFailed.value = true
  }
}

async function refreshContextIfDue(): Promise<void> {
  const now = Date.now()
  if (now - contextAt < CONTEXT_EVERY_MS) return
  contextAt = now
  await Promise.all([loadSparks(), loadActivity(), loadReleases()])
}

function clock(value: string): string {
  const at = new Date(value)
  if (Number.isNaN(at.getTime())) return value
  const pad = (n: number): string => String(n).padStart(2, '0')
  return `${pad(at.getHours())}:${pad(at.getMinutes())}`
}

function actor(entry: MergedAuditEntry): string {
  return entry.actorName || entry.actorId || 'someone'
}

function releaseHref(release: Release): string {
  return `/config/releases/${encodeURIComponent(release.channel)}/${release.releaseId}`
}
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <!-- Opens the shell's navigation below the `when="md"`
             breakpoint, where the menu is a drawer. -->
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader title="Overview" :updated-at="updatedAt">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <IonButton fill="outline" size="small" :disabled="loading" @click="refresh">
              Refresh
            </IonButton>
          </template>
        </PageHeader>

        <div v-if="loading" class="overview__busy">
          <IonSpinner name="dots" />
          <p>Loading the overview...</p>
        </div>

        <ErrorPanel
          v-else-if="failure !== null && overview === null"
          :message="failure.summary"
          :detail="failure.detail"
          :request-id="failure.reference"
          retry-label="Try again"
          @retry="refresh"
        />

        <template v-else-if="overview !== null">
          <ErrorPanel
            v-if="failure !== null"
            class="overview__stale"
            :message="failure.summary"
            :detail="failure.detail"
            :request-id="failure.reference"
            retry-label="Try again"
            @retry="refresh"
          />

          <!-- The page says what is missing rather than blanking. -->
          <p v-if="overview.degraded.length > 0" class="overview__degraded" role="status">
            Some figures are unavailable right now: {{ degradedText }}. The rest of the page is
            current.
          </p>

          <div class="overview__tiles">
            <StatTile
              class="overview__players"
              size="lg"
              label="Online players"
              :value="players ?? undefined"
              :empty="players === null ? 'Not reported' : undefined"
              :hint="
                players === null
                  ? 'The players metric is not exported yet'
                  : 'Peak today and trend are not reported yet'
              "
              data-testid="tile-players"
            />
            <StatTile
              label="Active matches"
              empty="Not reported"
              hint="No match metric is exported yet"
              data-testid="tile-matches"
            />
            <StatTile
              label="Auth success rate"
              empty="Not reported"
              hint="No auth success metric is exported yet"
              data-testid="tile-auth"
            />

            <section class="overview__host" aria-label="Host" data-testid="tile-host">
              <p class="overview__host-title">Host</p>
              <ul class="overview__host-list">
                <li v-for="meter in hostMeters" :key="meter.label">
                  <span class="overview__host-label">{{ meter.label }}</span>
                  <span
                    class="overview__host-value"
                    :class="`overview__host-value--${hostLevel(meter.value) ?? 'none'}`"
                  >
                    {{ percent(meter.value) }}
                  </span>
                </li>
              </ul>
            </section>
          </div>

          <p class="overview__summary" data-testid="status-summary">
            <span class="overview__count">
              <StatusIcon status="ok" /> {{ counts.healthy }} healthy
            </span>
            <span class="overview__count">
              <StatusIcon status="warn" /> {{ counts.degraded }} degraded
            </span>
            <span class="overview__count">
              <StatusIcon status="danger" /> {{ counts.down }} down
            </span>
            <span class="overview__count">
              <StatusIcon status="neutral" /> {{ counts.notMonitored }} not monitored
            </span>
          </p>

          <div class="overview__columns">
            <div class="overview__main">
              <h2 class="overview__heading">Game services</h2>
              <ul class="overview__rows" data-testid="game-services">
                <li v-for="row in gameRows" :key="row.service.name" class="overview__li">
                  <component
                    :is="row.to === null ? 'article' : RouterLink"
                    v-bind="row.to === null ? {} : { to: row.to }"
                    class="overview__card"
                    data-testid="service-card"
                  >
                    <StatusDot :status="row.health" compact />
                    <span class="overview__card-name" :title="row.service.name">
                      {{ row.service.name }}
                    </span>
                    <code
                      v-if="row.service.version !== ''"
                      class="overview__card-version"
                      :title="row.service.version"
                    >
                      {{ shortVersion(row.service.version) }}
                    </code>
                    <span v-else class="overview__card-version" />

                    <span class="overview__figures">
                      <span v-if="row.traffic.kind === 'not-collected'" class="overview__muted">
                        Metrics not collected
                      </span>
                      <span v-else-if="row.traffic.kind === 'idle'" class="overview__muted">
                        No traffic in last 5 min
                      </span>
                      <template v-else>
                        <span class="overview__figure">{{ row.traffic.rate }}</span>
                        <span
                          class="overview__figure"
                          :class="`overview__figure--${row.traffic.errorLevel}`"
                        >
                          {{ row.traffic.errors }}
                        </span>
                        <span class="overview__figure">{{ row.traffic.latency }}</span>
                      </template>
                    </span>

                    <RateSparkline
                      class="overview__spark"
                      :values="sparks[row.service.name] ?? []"
                      :label="`${row.service.name} request rate, last hour`"
                    />

                    <span
                      v-if="row.health === 'danger' || row.health === 'warn'"
                      class="overview__reason"
                      :title="row.service.reason"
                    >
                      {{
                        row.service.reason ||
                        (row.health === 'danger' ? 'Not answering' : 'Not ready')
                      }}
                    </span>
                    <span v-else-if="row.health === 'neutral'" class="overview__note">
                      Not monitored: no readiness probe reports on it
                    </span>
                  </component>
                </li>
              </ul>

              <div v-if="observabilityRows.length > 0" class="overview__stack">
                <button
                  type="button"
                  class="overview__stack-toggle"
                  :aria-expanded="observabilityOpen"
                  aria-controls="overview-stack"
                  data-testid="observability-toggle"
                  @click="observabilityOpen = !observabilityOpen"
                >
                  <span
                    class="overview__chevron"
                    :class="{ 'is-open': observabilityOpen }"
                    aria-hidden="true"
                    >▸</span
                  >
                  <span class="overview__stack-title">Observability stack</span>
                  <span class="overview__stack-summary">{{ observabilityLine }}</span>
                </button>
                <ul
                  v-show="observabilityOpen"
                  id="overview-stack"
                  class="overview__rows overview__rows--inner"
                >
                  <li v-for="row in observabilityRows" :key="row.service.name" class="overview__li">
                    <component
                      :is="row.to === null ? 'article' : RouterLink"
                      v-bind="row.to === null ? {} : { to: row.to }"
                      class="overview__card overview__card--quiet"
                      data-testid="stack-card"
                    >
                      <StatusDot :status="row.health" compact />
                      <span class="overview__card-name" :title="row.service.name">
                        {{ row.service.name }}
                      </span>
                      <code v-if="row.service.version !== ''" class="overview__card-version">
                        {{ shortVersion(row.service.version) }}
                      </code>
                      <span v-else class="overview__card-version" />
                      <span class="overview__figures">
                        <span class="overview__muted">
                          {{
                            row.health === 'ok'
                              ? 'Running'
                              : row.health === 'neutral'
                                ? 'Not monitored'
                                : row.service.reason ||
                                  (row.health === 'danger' ? 'Down' : 'Degraded')
                          }}
                        </span>
                      </span>
                    </component>
                  </li>
                </ul>
              </div>
            </div>

            <aside class="overview__side" aria-label="Recent changes and alerts">
              <Panel title="Recent activity">
                <p v-if="activityFailed" class="overview__muted">Could not load the audit log.</p>
                <p v-else-if="activity === null" class="overview__muted">Loading...</p>
                <p v-else-if="activity.length === 0" class="overview__muted">
                  Nothing recorded yet.
                </p>
                <ul v-else class="overview__feed" data-testid="recent-activity">
                  <li v-for="entry in activity" :key="entry.id">
                    <span class="overview__feed-line">
                      <time class="overview__feed-time" :datetime="entry.at">{{
                        clock(entry.at)
                      }}</time>
                      <strong>{{ actor(entry) }}</strong> {{ entry.action }}
                    </span>
                    <span v-if="entry.target" class="overview__feed-sub">{{ entry.target }}</span>
                  </li>
                </ul>
                <RouterLink class="overview__more" to="/dashboard/audit">
                  View audit log &rarr;
                </RouterLink>
              </Panel>

              <Panel title="Recent releases">
                <p v-if="releasesFailed" class="overview__muted">Could not load releases.</p>
                <p v-else-if="releases === null" class="overview__muted">Loading...</p>
                <p v-else-if="releases.length === 0" class="overview__muted">No releases yet.</p>
                <ul v-else class="overview__feed" data-testid="recent-releases">
                  <li v-for="release in releases" :key="`${release.channel}-${release.releaseId}`">
                    <span class="overview__feed-line">
                      <time class="overview__feed-time" :datetime="release.createdAt">{{
                        clock(release.createdAt)
                      }}</time>
                      <RouterLink :to="releaseHref(release)">
                        {{ release.channel }} #{{ release.releaseId }}
                      </RouterLink>
                    </span>
                    <span class="overview__feed-sub">
                      {{ release.message || 'No message' }} &middot; {{ release.createdBy }}
                    </span>
                  </li>
                </ul>
                <RouterLink class="overview__more" to="/config/releases">
                  All releases &rarr;
                </RouterLink>
              </Panel>

              <Panel title="Active alerts">
                <!-- Firing alerts: the page's job is "is anything wrong", and this
                     is the service's own answer to that. -->
                <section
                  v-if="alerts.length > 0"
                  :role="alertsCritical ? 'alert' : 'status'"
                  data-testid="overview-alerts"
                >
                  <h3 class="overview__alerts-heading">Firing alerts ({{ alerts.length }})</h3>
                  <ul class="overview__alerts-list">
                    <li
                      v-for="(alert, index) in alerts"
                      :key="`${alert.name}-${alert.activeAt}-${index}`"
                      class="overview__alert"
                      data-testid="overview-alert"
                    >
                      <span
                        class="overview__alert-badge"
                        :class="`overview__alert-badge--${alertSeverity(alert.severity)}`"
                      >
                        {{ alertSeverity(alert.severity) }}
                      </span>
                      <span class="overview__alert-summary">{{ alertSummary(alert) }}</span>
                      <span v-if="alert.service !== ''" class="overview__alert-service">
                        {{ alert.service }}
                      </span>
                      <span class="overview__alert-time">
                        since {{ relativeTime(alert.activeAt, updatedAt ?? 0) }}
                      </span>
                    </li>
                  </ul>
                </section>
                <p v-else class="overview__plain" data-testid="overview-no-alerts">
                  No active alerts
                </p>
              </Panel>
            </aside>
          </div>
        </template>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.overview__busy {
  align-items: center;
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding-top: var(--ds-space-6);
}

.overview__stale {
  margin-bottom: var(--ds-space-4);
}

.overview__degraded {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text);
  margin: 0 0 var(--ds-space-4);
  padding: var(--ds-space-2) var(--ds-space-3);
}

/* Players first and widest; the host is the smallest tile. */
.overview__tiles {
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: repeat(2, minmax(0, 1fr));
  margin-bottom: var(--ds-space-4);
}

.overview__players {
  grid-column: 1 / -1;
}

@media (min-width: 1100px) {
  .overview__tiles {
    grid-template-columns: 1.7fr 1fr 1fr 0.8fr;
  }

  .overview__players {
    grid-column: auto;
  }
}

.overview__host {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-lg);
  box-shadow: var(--ds-shadow-1);
  grid-column: 1 / -1;
  padding: var(--ds-space-3) var(--ds-space-4);
}

@media (min-width: 1100px) {
  .overview__host {
    grid-column: auto;
  }
}

.overview__host-title {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-1);
}

.overview__host-list {
  display: grid;
  gap: 2px;
  list-style: none;
  margin: 0;
  padding: 0;
}

.overview__host-list li {
  display: flex;
  font-size: var(--ds-font-size-sm);
  justify-content: space-between;
}

.overview__host-label {
  color: var(--ds-text-muted);
}

.overview__host-value {
  font-variant-numeric: tabular-nums;
  font-weight: 600;
}

.overview__host-value--warn {
  color: var(--ds-warn);
}

.overview__host-value--danger {
  color: var(--ds-danger);
}

.overview__summary {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-md);
  gap: var(--ds-space-2) var(--ds-space-5);
  margin: 0 0 var(--ds-space-4);
}

.overview__count {
  align-items: center;
  display: inline-flex;
  font-variant-numeric: tabular-nums;
  gap: var(--ds-space-2);
}

.overview__columns {
  align-items: start;
  display: grid;
  gap: var(--ds-space-5);
  grid-template-columns: minmax(0, 1fr);
}

@media (min-width: 1100px) {
  .overview__columns {
    grid-template-columns: minmax(0, 1fr) 22rem;
  }
}

.overview__heading {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  letter-spacing: 0.08em;
  margin: 0 0 var(--ds-space-2);
  text-transform: uppercase;
}

.overview__rows {
  display: grid;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.overview__rows--inner {
  margin-top: var(--ds-space-2);
}

/* One compact RED row: state, name, version, figures, sparkline. The reason or
 * note, when there is one, takes a line of its own under the figures. */
.overview__card {
  align-items: center;
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  box-shadow: var(--ds-shadow-1);
  color: var(--ds-text);
  column-gap: var(--ds-space-3);
  display: grid;
  grid-template-columns: 1rem minmax(6rem, 9rem) 5rem minmax(0, 1fr) 6rem;
  padding: var(--ds-space-2) var(--ds-space-4);
  row-gap: 2px;
  text-decoration: none;
}

a.overview__card:hover,
a.overview__card:focus-visible {
  border-color: var(--ds-accent);
  outline: none;
}

.overview__card--quiet {
  box-shadow: none;
  grid-template-columns: 1rem minmax(6rem, 9rem) 5rem minmax(0, 1fr);
}

.overview__card-name {
  font-family: var(--ds-font-heading);
  font-weight: 700;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.overview__card-version {
  color: var(--ds-text-muted);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
}

.overview__figures {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-sm);
  font-variant-numeric: tabular-nums;
  gap: 0 var(--ds-space-4);
  min-width: 0;
}

.overview__figure--warn {
  color: var(--ds-warn);
  font-weight: 600;
}

.overview__figure--danger {
  color: var(--ds-danger);
  font-weight: 600;
}

.overview__muted {
  color: var(--ds-text-muted);
}

.overview__spark {
  justify-self: end;
}

.overview__reason,
.overview__note {
  font-size: var(--ds-font-size-xs);
  grid-column: 2 / -1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.overview__reason {
  color: var(--ds-text);
}

.overview__note {
  color: var(--ds-text-muted);
}

.overview__stack {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  margin-top: var(--ds-space-4);
  padding: var(--ds-space-1);
}

.overview__stack-toggle {
  align-items: center;
  background: none;
  border: 0;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text);
  cursor: pointer;
  display: flex;
  font: inherit;
  gap: var(--ds-space-3);
  padding: var(--ds-space-2) var(--ds-space-3);
  text-align: left;
  width: 100%;
}

.overview__stack-toggle:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.overview__stack-title {
  font-family: var(--ds-font-heading);
  font-weight: 700;
}

.overview__stack-summary {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin-left: auto;
}

.overview__chevron {
  color: var(--ds-text-muted);
  display: inline-block;
  transition: transform var(--ds-motion-fast) ease;
}

.overview__chevron.is-open {
  transform: rotate(90deg);
}

.overview__stack .overview__rows--inner {
  padding: 0 var(--ds-space-2) var(--ds-space-2);
}

.overview__side {
  display: grid;
  gap: var(--ds-space-4);
}

.overview__feed {
  display: grid;
  gap: var(--ds-space-3);
  list-style: none;
  margin: 0 0 var(--ds-space-3);
  padding: 0;
}

.overview__feed li {
  display: grid;
  font-size: var(--ds-font-size-sm);
  gap: 2px;
}

.overview__feed-time {
  color: var(--ds-text-muted);
  font-variant-numeric: tabular-nums;
  margin-right: var(--ds-space-2);
}

.overview__feed-sub {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  overflow-wrap: anywhere;
}

.overview__more {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  text-decoration: none;
}

.overview__plain {
  margin: 0;
}

.overview__alerts-heading {
  font-size: var(--ds-font-size-md);
  margin: 0 0 var(--ds-space-2);
}

.overview__alerts-list {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.overview__alert {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-2);
}

.overview__alert-badge {
  border-radius: var(--ds-radius-pill);
  font-size: var(--ds-font-size-xs);
  font-weight: 700;
  padding: 0 var(--ds-space-2);
  text-transform: uppercase;
}

.overview__alert-badge--critical {
  background: var(--ds-danger-soft);
  color: var(--ds-danger);
}

.overview__alert-badge--warning {
  background: var(--ds-warn-soft);
  color: var(--ds-warn);
}

.overview__alert-badge--other {
  background: var(--ds-neutral-soft);
  color: var(--ds-neutral);
}

.overview__alert-summary {
  font-weight: 600;
}

.overview__alert-service,
.overview__alert-time {
  color: var(--ds-text-muted);
}

.overview__alert-time {
  margin-left: auto;
}

/* Narrow: the row stacks. Name and version share a line, the figures take the
 * next, and the sparkline sits beside them rather than forcing a scroll. */
@media (max-width: 720px) {
  .overview__card {
    grid-template-columns: 1rem minmax(0, 1fr) auto;
  }

  .overview__card--quiet {
    grid-template-columns: 1rem minmax(0, 1fr) auto;
  }

  .overview__figures {
    grid-column: 2 / -1;
    grid-row: 2;
  }

  .overview__spark {
    grid-column: 2 / -1;
    grid-row: 3;
    justify-self: start;
  }
}
</style>
