<script setup lang="ts">
import { computed } from 'vue'

import { Panel, StatusBadge } from '@/components/ui'
import type { ApplyFeedback } from '@/composables/useApplyFeedback'

/**
 * Where a save has got to: saved and pending (with a countdown to when the enforcers
 * should hold it), applied (with the time), or late. It is drawn from one
 * `useApplyFeedback`, and draws nothing until something has been saved, so a viewer's
 * screen, which cannot save, is the same as it was - unless an enforcer is ahead of ops,
 * which means the policy on the page is not in force and is shown on every screen.
 */

const props = defineProps<{
  feedback: ApplyFeedback
  /** What was saved, for the headline: "Maintenance" or "The update gate". */
  subject: string
}>()

const f = props.feedback

function clock(ms: number | null): string {
  if (ms === null) return ''
  const at = new Date(ms)
  const pad = (n: number): string => String(n).padStart(2, '0')
  return `${pad(at.getHours())}:${pad(at.getMinutes())}:${pad(at.getSeconds())}`
}

function lastSeen(seconds: number): string {
  return seconds < 1 ? 'just now' : `${Math.round(seconds)} s ago`
}

const expected = computed(() => Math.round(f.expectedSeconds.value))
const percent = computed(() => Math.round(f.progress.value * 100))
</script>

<template>
  <Panel
    v-if="f.phase.value !== 'idle' || f.aheadEnforcers.value.length > 0"
    title="Is it live yet?"
  >
    <div role="status" data-testid="apply-status" :data-phase="f.phase.value">
      <template v-if="f.phase.value === 'pending'">
        <p class="apply__headline">
          <StatusBadge status="info">pending</StatusBadge>
          Saved, pending. The gateways pick it up within about {{ expected }} s.
        </p>
        <div
          class="apply__bar"
          role="progressbar"
          aria-label="Time until the enforcers pick it up"
          aria-valuemin="0"
          aria-valuemax="100"
          :aria-valuenow="percent"
        >
          <div class="apply__fill" :style="{ width: `${percent}%` }" />
        </div>
        <p class="apply__note" data-testid="apply-countdown">
          {{
            f.remainingSeconds.value > 0
              ? `About ${f.remainingSeconds.value} s to go.`
              : 'Any moment now.'
          }}
        </p>
      </template>

      <p v-else-if="f.phase.value === 'applied'" class="apply__headline">
        <StatusBadge status="ok">applied</StatusBadge>
        Applied at {{ clock(f.appliedAt.value) }}. {{ subject }} is in force on every enforcer ops
        has seen.
      </p>

      <div
        v-else-if="f.phase.value === 'timeout'"
        class="apply__warn"
        role="alert"
        data-testid="apply-timeout"
      >
        <StatusBadge status="warn">late</StatusBadge>
        Saved at {{ clock(f.savedAt.value) }}, but not every enforcer has picked it up after
        {{ expected * 2 }} s. {{ subject }} is saved; players may still see the old behaviour until
        the enforcers below catch up.
      </div>

      <div
        v-if="f.aheadEnforcers.value.length > 0"
        class="apply__warn"
        role="alert"
        data-testid="apply-ahead"
      >
        <StatusBadge status="danger">ahead of ops</StatusBadge>
        {{
          f.aheadEnforcers.value
            .map((entry) => `${entry.role}${entry.instance ? ` (${entry.instance})` : ''}`)
            .join(', ')
        }}
        holds a revision above ops's {{ f.status.value?.snapshotRevision }}, so it is refusing the
        current policy and still enforcing an older one. Save this page again: the save is given a
        revision above every one the enforcers hold.
      </div>
      <p v-if="f.staleEnforcers.value.length > 0" class="apply__warn" data-testid="apply-stale">
        <StatusBadge status="warn">silent</StatusBadge>
        {{
          f.staleEnforcers.value
            .map((entry) => `${entry.role}${entry.instance ? ` (${entry.instance})` : ''}`)
            .join(', ')
        }}
        has not polled ops for over 90 s, so what it holds is unknown.
      </p>
      <p v-if="f.failed.value" class="apply__note" data-testid="apply-failed">
        The last status read failed; this is the last answer received.
      </p>

      <table
        v-if="f.status.value !== null && f.status.value.enforcers.length > 0"
        class="apply__table"
        data-testid="apply-enforcers"
      >
        <caption>
          Revision
          {{
            f.status.value.snapshotRevision
          }}
          is current.
        </caption>
        <thead>
          <tr>
            <th scope="col">Role</th>
            <th scope="col">Instance</th>
            <th scope="col">Holds revision</th>
            <th scope="col">Last seen</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="entry in f.status.value.enforcers"
            :key="`${entry.role}/${entry.instance}`"
            :data-testid="`apply-row-${entry.role}${entry.instance ? `-${entry.instance}` : ''}`"
          >
            <td>{{ entry.role }}</td>
            <td>{{ entry.instance || 'unnamed' }}</td>
            <td>
              {{ entry.heldRevision === 0 ? 'none' : entry.heldRevision }}
              <StatusBadge v-if="entry.ahead" status="danger" small>
                ahead of ops: refusing the current policy
              </StatusBadge>
              <StatusBadge
                v-else-if="entry.heldRevision < f.status.value.snapshotRevision"
                status="warn"
                small
              >
                behind
              </StatusBadge>
            </td>
            <td>{{ lastSeen(entry.ageSeconds) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </Panel>
</template>

<style scoped>
.apply__headline {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin: 0 0 var(--ds-space-2);
}

.apply__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0;
}

.apply__bar {
  background: var(--ds-border);
  border-radius: var(--ds-radius-md);
  height: 6px;
  overflow: hidden;
}

.apply__fill {
  background: var(--ds-ok);
  height: 100%;
  transition: width 1s linear;
}

.apply__warn {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  margin: var(--ds-space-2) 0;
  padding: var(--ds-space-2) var(--ds-space-3);
}

.apply__table {
  border-collapse: collapse;
  font-size: var(--ds-font-size-sm);
  margin-top: var(--ds-space-3);
  width: 100%;
}

.apply__table caption {
  color: var(--ds-text-muted);
  padding-bottom: var(--ds-space-1);
  text-align: left;
}

.apply__table th,
.apply__table td {
  border-bottom: 1px solid var(--ds-border);
  padding: var(--ds-space-1) var(--ds-space-2);
  text-align: left;
}
</style>
