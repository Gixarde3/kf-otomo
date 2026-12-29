import { http, HttpResponse } from 'msw'

/**
 * The fixture API for the experiments pages. The bodies are the shapes Session writes:
 * `experimentSummary` in services/session/internal/api/experiments.go for the list, and
 * `experiments.Results` (services/session/internal/experiments/results.go) for the results,
 * with the stats package's `SRMResult`, `Interval` and `Look` field names.
 *
 * `onboarding_tips` is a healthy running experiment, `price_test` one whose split is broken,
 * and any other id is a 404 `not_found`, as Session answers an id the release does not hold.
 */

const BASE = '/api/admin/session/experiments'

const LIST = {
  release_id: 42,
  experiments: [
    {
      id: 'onboarding_tips',
      description: 'Do tips on the first screen bring players back the next day?',
      status: 'running',
      starts_at: '2026-12-01T00:00:00Z',
      ends_at: '2026-12-29T00:00:00Z',
      primary_metric: 'day1_retention',
      metrics: ['day1_retention', 'sessions_per_player'],
      variants: [
        { id: 'control', weight: 5000 },
        { id: 'tips', weight: 5000, description: 'three tips on the first screen' },
      ],
      targets: ['ui.presentation:/onboarding'],
    },
    {
      id: 'price_test',
      description: '',
      status: 'running',
      starts_at: '2026-12-01T00:00:00Z',
      ends_at: '2026-12-29T00:00:00Z',
      primary_metric: 'economy_spend',
      metrics: ['economy_spend'],
      variants: [
        { id: 'control', weight: 5000 },
        { id: 'cheap', weight: 5000 },
      ],
      targets: ['economy.shop:/offers'],
    },
  ],
}

const RESULTS: Record<string, unknown> = {
  onboarding_tips: {
    experiment: 'onboarding_tips',
    status: 'running',
    computed_through: '2026-12-10',
    decision: 'stop_early',
    decision_reason:
      'The always-valid sequential test on day1_retention is conclusive for tips; the experiment may be stopped and read.',
    enrollment: [
      { variant: 'control', weight: 5000, enrolled: 2000 },
      { variant: 'tips', weight: 5000, enrolled: 2012 },
    ],
    srm: { chi_square: 0.0359, df: 1, p_value: 0.8497, mismatch: false },
    metrics: [
      {
        metric: 'day1_retention',
        kind: 'proportion',
        primary: true,
        variants: [
          { variant: 'control', n: 2000, value: 0.3 },
          { variant: 'tips', n: 2012, value: 0.4 },
        ],
        comparisons: [
          {
            variant: 'tips',
            control: 'control',
            difference: 0.1,
            relative: 0.3333,
            interval: { low: 0.0709, high: 0.1288 },
            p_value: 0.0000001,
            significant: true,
            sequential: {
              difference: 0.1,
              lambda: 1.2e9,
              p_value: 0.0000001,
              interval: { low: 0.05, high: 0.15 },
              reject: true,
            },
          },
        ],
        sample_size: { needed_per_variant: 1374, smallest_variant_n: 2000, reached: true },
      },
      {
        metric: 'sessions_per_player',
        kind: 'mean',
        primary: false,
        variants: [
          { variant: 'control', n: 1800, value: 3.1, std_dev: 2.2 },
          { variant: 'tips', n: 1790, value: 3.3, std_dev: 2.4 },
        ],
        comparisons: [
          {
            variant: 'tips',
            control: 'control',
            difference: 0.2,
            relative: 0.0645,
            interval: { low: 0.049, high: 0.351 },
            p_value: 0.0094,
            significant: true,
          },
        ],
      },
    ],
  },
  price_test: {
    experiment: 'price_test',
    status: 'running',
    computed_through: '2026-12-10',
    decision: 'do_not_read',
    decision_reason:
      'The enrolled counts do not match the variant weights (sample-ratio mismatch, p < 0.001). Find the cause before reading any metric.',
    enrollment: [
      { variant: 'control', weight: 5000, enrolled: 1500 },
      { variant: 'cheap', weight: 5000, enrolled: 1000 },
    ],
    srm: { chi_square: 100, df: 1, p_value: 1.5e-23, mismatch: true },
    metrics: [
      {
        metric: 'economy_spend',
        kind: 'mean',
        primary: true,
        variants: [
          { variant: 'control', n: 1400, value: 12.5, std_dev: 20 },
          { variant: 'cheap', n: 950, value: 14.1, std_dev: 22 },
        ],
        comparisons: [
          {
            variant: 'cheap',
            control: 'control',
            difference: 1.6,
            relative: 0.128,
            interval: { low: -0.12, high: 3.32 },
            p_value: 0.068,
            significant: false,
          },
        ],
        sample_size: { needed_per_variant: 3140, smallest_variant_n: 950, reached: false },
      },
    ],
  },
}

export const experimentHandlers = [
  http.get(BASE, () => HttpResponse.json(LIST)),
  http.get(`${BASE}/:id/results`, ({ params }) => {
    const body = RESULTS[String(params.id)]
    if (body === undefined) {
      return HttpResponse.json(
        {
          error: {
            code: 'not_found',
            message: 'no experiment with that id is published',
            request_id: 'req-exp-1',
          },
        },
        { status: 404 },
      )
    }
    return HttpResponse.json(body)
  }),
]
