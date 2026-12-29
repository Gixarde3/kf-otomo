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
import { computed, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import {
  getOverview,
  getSeries,
  listLogs,
  type LogLine,
  type SeriesResult,
  type ServiceOverview,
} from '@/api/dashboard'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { zeroFillOutages } from '@/charts/gaps'
import {
  isPollingRange,
  parseRangeKey,
  parseTo,
  rangeByKey,
  rangeQuery,
  resolveWindow,
  SERIES_RANGES,
  type SeriesWindow,
} from '@/charts/range'
import TimeSeriesChart from '@/components/charts/TimeSeriesChart.vue'
import LogList from '@/components/logs/LogList.vue'
import {
  Breadcrumbs,
  DangerZone,
  EmptyState,
  ErrorPanel,
  Grid,
  PageHeader,
  Panel,
  STATUS_LABELS,
  StatusDot,
  Toolbar,
} from '@/components/ui'
import { serviceHealth } from '@/dashboard/overview'
import { usePolling } from '@/composables/usePolling'

/**
 * One service's own page: who it is and whether it is well (name, state, version),
 * the templates the detail endpoint offers drawn as uPlot charts (RED first), its
 * recent log lines, and, only if it has any, a danger zone.
 *
 * Uptime and last deploy are not reported by the Dashboard (there is no metric or
 * endpoint behind either), so the header says "Not reported" rather than guessing.
 *
 * The range lives in the URL (`?range=6h`, `?to=<unix>`), not in component
 * state, so a link is shareable and a reload rebuilds the same picture. Every
 * template is fetched concurrently: they share a window and a failure in one
 * must not blank the rest, so each panel owns its own error and retry.
 *
 * A short range polls every 30s through `usePolling`, which already holds no
 * timer while the tab is hidden. A 24h/7d window moves too slowly to be worth
 * the request, and a pinned `to` is fixed by definition, so neither polls.
 */

interface ChartSpec {
  key: string
  /** The `Panel` this chart renders inside; several charts may share one. */
  panel: string
  title: string
  unit: string
  templates: string[]
  /**
   * Draw "no samples" as 0 rather than as a gap. Only for a count or rate where
   * nothing recorded really means nothing happened. A latency, a ratio or a size
   * with no sample is unknown, and 0 would read as a perfect or an empty one.
   */
  zeroFill?: boolean
}

/**
 * The templates to draw, grouped exactly as the page presents them. Latency is
 * three templates on one chart; the Go runtime figures have incompatible units
 * (count, bytes, seconds) and so get a chart each inside one panel.
 */
const CHART_SPECS: readonly ChartSpec[] = [
  {
    key: 'traffic',
    panel: 'Traffic',
    title: 'Traffic',
    unit: 'req/s',
    templates: ['rps_by_status'],
    zeroFill: true,
  },
  {
    key: 'latency',
    panel: 'Latency',
    title: 'Latency',
    unit: 'ms',
    templates: ['latency_p50', 'latency_p95', 'latency_p99'],
  },
  {
    key: 'error_ratio',
    panel: 'Error ratio',
    title: 'Error ratio',
    unit: '%',
    templates: ['error_ratio'],
  },
  { key: 'cpu', panel: 'CPU', title: 'CPU', unit: 'cores', templates: ['cpu'] },
  { key: 'memory', panel: 'Memory', title: 'Memory', unit: 'bytes', templates: ['memory'] },
  {
    key: 'goroutines',
    panel: 'Go runtime',
    title: 'Goroutines',
    unit: 'count',
    templates: ['goroutines'],
  },
  {
    key: 'heap_inuse',
    panel: 'Go runtime',
    title: 'Heap in use',
    unit: 'bytes',
    templates: ['heap_inuse'],
  },
  {
    key: 'gc_pause_max',
    panel: 'Go runtime',
    title: 'GC pause max',
    unit: 's',
    templates: ['gc_pause_max'],
  },
]

/**
 * Charts only one service has, keyed by its name. The matchmaker's are the
 * 03-matchmaker §10 series: how many parties wait, how long, what
 * became of the matches, what the Allocator answered and what the repair pass
 * did. Every other service's page asks for none of them.
 */
const SERVICE_CHART_SPECS: Readonly<Record<string, readonly ChartSpec[]>> = {
  matchmaker: [
    {
      key: 'mm_queue_depth',
      panel: 'Matchmaking',
      title: 'Parties waiting',
      unit: 'count',
      templates: ['mm_queue_depth'],
    },
    {
      key: 'mm_wait_p95',
      panel: 'Matchmaking',
      title: 'Wait p95 before a match',
      unit: 's',
      templates: ['mm_wait_p95'],
    },
    {
      key: 'mm_matches',
      panel: 'Matchmaking',
      title: 'Matches by result',
      unit: 'count',
      templates: ['mm_matches'],
      zeroFill: true,
    },
    {
      key: 'mm_allocator_calls',
      panel: 'Matchmaking',
      title: 'Allocator calls by result',
      unit: 'req/s',
      templates: ['mm_allocator_calls'],
      zeroFill: true,
    },
    {
      key: 'mm_repairs',
      panel: 'Matchmaking',
      title: 'Repairs by kind and result',
      unit: 'count',
      templates: ['mm_repairs'],
      zeroFill: true,
    },
  ],
}

// RED first, in its own order (rate, errors, duration), then what the service
// itself is for, then the machine's own figures: what players feel before what
// the process is doing.
const PANEL_ORDER = [
  'Traffic',
  'Error ratio',
  'Latency',
  'Matchmaking',
  'CPU',
  'Memory',
  'Go runtime',
]

const POLL_INTERVAL_MS = 30_000

interface ChartView extends ChartSpec {
  data: { t: number[]; series: { name: string; values: (number | null)[] }[] } | null
  error: FailureMessage | null
}

const route = useRoute()
const router = useRouter()

const results = ref<Record<string, SeriesResult | null>>({})
const errors = ref<Record<string, FailureMessage | null>>({})

const serviceName = computed(() => {
  const name = route.params.name
  return typeof name === 'string' ? name : ''
})

const chartSpecs = computed<readonly ChartSpec[]>(() => [
  ...CHART_SPECS,
  ...(SERVICE_CHART_SPECS[serviceName.value] ?? []),
])

const allTemplates = computed<string[]>(() => [
  ...new Set(chartSpecs.value.flatMap((chart) => chart.templates)),
])

const rangeKey = computed(() => parseRangeKey(route.query.range))
const range = computed(() => rangeByKey(rangeKey.value))
const pinnedTo = computed(() => parseTo(route.query.to))

function currentWindow(): SeriesWindow {
  return resolveWindow(range.value, Date.now(), pinnedTo.value)
}

function setResult(
  template: string,
  result: SeriesResult | null,
  error: FailureMessage | null,
): void {
  results.value = { ...results.value, [template]: result }
  errors.value = { ...errors.value, [template]: error }
}

async function fetchTemplate(
  template: string,
  window: SeriesWindow,
  signal?: AbortSignal,
): Promise<void> {
  if (serviceName.value === '') return
  try {
    const result = await getSeries(
      serviceName.value,
      template,
      { from: window.from, to: window.to, step: window.step },
      signal,
    )
    setResult(template, result, null)
  } catch (error) {
    // A hide/unmount or a range change aborts the request; that is not a
    // failure to draw attention to.
    if (signal?.aborted === true) return
    setResult(template, null, describeFailure(error))
  }
}

const summary = ref<ServiceOverview | null>(null)
/** `known`: the overview answered; `unknown`: it did not, so no state is claimed. */
const summaryKnown = ref(false)
const logs = ref<LogLine[] | null>(null)
const logsFailure = ref<FailureMessage | null>(null)

const health = computed(() => (summary.value === null ? 'neutral' : serviceHealth(summary.value)))
const healthLabel = computed(() => {
  const service = summary.value
  if (service === null) return STATUS_LABELS.neutral
  const state = serviceHealth(service)
  // The service's own words explain a Degraded or Down state.
  if ((state === 'warn' || state === 'danger') && service.reason !== '') {
    return `${STATUS_LABELS[state]}: ${service.reason}`
  }
  return STATUS_LABELS[state]
})

async function loadSummary(): Promise<void> {
  try {
    const overview = await getOverview()
    summary.value = overview.services.find((service) => service.name === serviceName.value) ?? null
    summaryKnown.value = true
  } catch {
    // The charts and logs stand on their own; the header just claims nothing.
    summaryKnown.value = false
  }
}

const LOG_LINES = 25

async function loadLogs(): Promise<void> {
  if (serviceName.value === '') return
  try {
    logs.value = await listLogs({ service: serviceName.value, limit: LOG_LINES })
    logsFailure.value = null
  } catch (error) {
    logsFailure.value = describeFailure(error)
  }
}

const logsLink = computed(() => ({
  path: '/dashboard/logs',
  query: { service: serviceName.value },
}))

/**
 * The destructive actions a service has. None exist in the API today (there is no
 * restart or rollback call for a service), so the zone is not drawn; when one is
 * added it goes here and the zone appears. An empty zone would be noise.
 */
interface DangerAction {
  key: string
  title: string
  description: string
  label: string
  run: () => void
}

const dangerActions: DangerAction[] = []

async function load(signal?: AbortSignal): Promise<void> {
  const window = currentWindow()
  void loadSummary()
  void loadLogs()
  await Promise.all(allTemplates.value.map((template) => fetchTemplate(template, window, signal)))
}

function toChartView(spec: ChartSpec): ChartView {
  const error =
    spec.templates
      .map((template) => errors.value[template])
      .find((failure): failure is FailureMessage => failure != null) ?? null
  const loaded = spec.templates
    .map((template) => results.value[template])
    .filter((result): result is SeriesResult => result != null)
  const series = loaded.flatMap((result) => result.series)
  const data =
    error === null && loaded.length === spec.templates.length && loaded[0] !== undefined
      ? {
          t: loaded[0].t,
          series:
            spec.zeroFill === true
              ? series.map((column) => ({ ...column, values: zeroFillOutages(column.values) }))
              : series,
        }
      : null
  return { ...spec, data, error }
}

const charts = computed<ChartView[]>(() => chartSpecs.value.map(toChartView))

const panels = computed(() =>
  PANEL_ORDER.map((title) => ({
    title,
    charts: charts.value.filter((chart) => chart.panel === title),
  })).filter((panel) => panel.charts.length > 0),
)

/** `clamped` is the service saying it narrowed the window; the page must too. */
const clamped = computed(() =>
  Object.values(results.value).some((result) => result?.clamped === true),
)

const polling = usePolling({ fn: (signal) => load(signal), intervalMs: POLL_INTERVAL_MS })

function shouldPoll(): boolean {
  return isPollingRange(range.value) && pinnedTo.value === undefined
}

function syncPolling(): void {
  if (shouldPoll()) polling.start()
  else polling.stop()
}

function selectRange(key: string): void {
  if (key === rangeKey.value) return
  // `replace` rather than `push`: the range is a view of the page's state, and
  // flooding the back stack with every click would make Back unusable.
  void router.replace({ query: rangeQuery(key, pinnedTo.value) })
}

function retry(chart: ChartView): void {
  const window = currentWindow()
  for (const template of chart.templates) setResult(template, results.value[template], null)
  void Promise.all(chart.templates.map((template) => fetchTemplate(template, window)))
}

// Auto-starts the poll on mount. A long or pinned range stops that poll and
// loads once by hand: `stop()` aborts the in-flight first poll, so the initial
// read has to be issued again after it rather than left to the aborted one.
onMounted(() => {
  if (!shouldPoll()) {
    polling.stop()
    void load()
  }
})

watch([rangeKey, pinnedTo], () => {
  void load()
  syncPolling()
})
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader :title="serviceName">
          <template #breadcrumb>
            <Breadcrumbs />
          </template>
          <template #actions>
            <Toolbar>
              <IonButton
                v-for="candidate in SERIES_RANGES"
                :key="candidate.key"
                size="small"
                :fill="candidate.key === rangeKey ? 'solid' : 'clear'"
                :data-testid="`range-${candidate.key}`"
                :data-selected="candidate.key === rangeKey ? 'true' : 'false'"
                @click="selectRange(candidate.key)"
              >
                {{ candidate.label }}
              </IonButton>
            </Toolbar>
          </template>
        </PageHeader>

        <dl v-if="summaryKnown" class="service__facts" data-testid="service-facts">
          <div class="service__fact">
            <dt>Status</dt>
            <dd data-testid="service-status">
              <StatusDot :status="health" :label="healthLabel" />
            </dd>
          </div>
          <div class="service__fact">
            <dt>Version</dt>
            <dd>
              <code v-if="summary !== null && summary.version !== ''">{{ summary.version }}</code>
              <span v-else class="service__muted">Not reported</span>
            </dd>
          </div>
          <div class="service__fact">
            <dt>Uptime</dt>
            <dd class="service__muted">Not reported</dd>
          </div>
          <div class="service__fact">
            <dt>Last deploy</dt>
            <dd class="service__muted">Not reported</dd>
          </div>
        </dl>

        <p v-if="clamped" class="service__clamped" role="status">showing the last 7 days</p>

        <Grid :min="420" :gap="4">
          <Panel v-for="panel in panels" :key="panel.title" :title="panel.title">
            <div class="service__charts">
              <div v-for="chart in panel.charts" :key="chart.key" class="service__chart">
                <h3 v-if="panel.charts.length > 1" class="service__chart-title">
                  {{ chart.title }}
                </h3>
                <TimeSeriesChart
                  v-if="chart.data !== null"
                  :t="chart.data.t"
                  :series="chart.data.series"
                  :unit="chart.unit"
                  :height="220"
                />
                <ErrorPanel
                  v-else-if="chart.error !== null"
                  :message="chart.error.summary"
                  :detail="chart.error.detail"
                  :request-id="chart.error.reference"
                  retry-label="Retry"
                  @retry="retry(chart)"
                />
                <p v-else class="service__chart-loading">
                  <IonSpinner name="dots" />
                  Loading...
                </p>
              </div>
            </div>
          </Panel>
        </Grid>

        <Panel class="service__logs" title="Recent logs">
          <template #actions>
            <RouterLink class="service__more" :to="logsLink">Open in Logs &rarr;</RouterLink>
          </template>
          <ErrorPanel
            v-if="logsFailure !== null"
            :message="logsFailure.summary"
            :detail="logsFailure.detail"
            :request-id="logsFailure.reference"
            retry-label="Retry"
            @retry="loadLogs"
          />
          <p v-else-if="logs === null" class="service__muted">
            <IonSpinner name="dots" /> Loading...
          </p>
          <EmptyState v-else-if="logs.length === 0" title="No recent log lines for this service" />
          <LogList v-else :rows="logs" height="18rem" data-testid="service-logs" />
        </Panel>

        <DangerZone v-if="dangerActions.length > 0" class="service__danger">
          <div v-for="action in dangerActions" :key="action.key">
            <div>
              <strong>{{ action.title }}</strong>
              <p class="service__muted">{{ action.description }}</p>
            </div>
            <IonButton fill="outline" color="danger" @click="action.run">
              {{ action.label }}
            </IonButton>
          </div>
        </DangerZone>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.service__facts {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-lg);
  box-shadow: var(--ds-shadow-1);
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3) var(--ds-space-6);
  margin: 0 0 var(--ds-space-4);
  padding: var(--ds-space-3) var(--ds-space-4);
}

.service__fact dt {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  letter-spacing: 0.06em;
  margin-bottom: 2px;
  text-transform: uppercase;
}

.service__fact dd {
  font-size: var(--ds-font-size-md);
  margin: 0;
}

.service__muted {
  color: var(--ds-text-muted);
}

.service__logs,
.service__danger {
  margin-top: var(--ds-space-4);
}

.service__more {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  text-decoration: none;
}

.service__clamped {
  background: var(--ds-info-soft);
  border: 1px solid var(--ds-info);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text);
  margin: 0 0 var(--ds-space-4);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.service__charts {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-4);
}

.service__chart-title {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  margin: 0 0 var(--ds-space-1);
}

.service__chart-loading {
  align-items: center;
  color: var(--ds-text-muted);
  display: flex;
  gap: var(--ds-space-2);
  margin: 0;
  min-height: 220px;
}
</style>
