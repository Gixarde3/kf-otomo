<script setup lang="ts">
import { computed } from 'vue'

/**
 * A tiny trend line with no axes, for a row that has a few hundred pixels and a
 * lot to say. A `null` is a gap, not a zero, so the line breaks there instead of
 * dropping to the floor. The line takes the accent colour; with fewer than two
 * real points there is nothing to draw and the component renders nothing.
 */

const props = withDefaults(
  defineProps<{
    values: readonly (number | null)[]
    width?: number
    height?: number
    label?: string
  }>(),
  { width: 96, height: 28, label: 'Trend' },
)

const PAD = 2

const path = computed(() => {
  const real = props.values.filter((value): value is number => value !== null)
  if (real.length < 2) return ''
  const min = Math.min(...real)
  const max = Math.max(...real)
  const span = max - min || 1
  const step = (props.width - PAD * 2) / Math.max(props.values.length - 1, 1)
  let drawing = false
  let d = ''
  props.values.forEach((value, index) => {
    if (value === null) {
      drawing = false
      return
    }
    const x = PAD + index * step
    const y = props.height - PAD - ((value - min) / span) * (props.height - PAD * 2)
    d += `${drawing ? 'L' : 'M'}${x.toFixed(1)} ${y.toFixed(1)}`
    drawing = true
  })
  return d
})
</script>

<template>
  <svg
    v-if="path !== ''"
    class="sparkline"
    :width="width"
    :height="height"
    :viewBox="`0 0 ${width} ${height}`"
    role="img"
    :aria-label="label"
  >
    <path
      :d="path"
      fill="none"
      stroke="currentColor"
      stroke-width="1.6"
      stroke-linecap="round"
      stroke-linejoin="round"
    />
  </svg>
</template>

<style scoped>
.sparkline {
  color: var(--ds-accent);
  display: block;
  flex: none;
}
</style>
