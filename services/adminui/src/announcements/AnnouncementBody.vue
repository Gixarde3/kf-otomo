<script lang="ts">
import { computed, defineComponent, h, type VNode } from 'vue'

import { parseBody, type BodyNode } from '@/announcements/html'

/**
 * An announcement body drawn the way a game draws it (src/announcements/html.ts): plain text with
 * its line breaks, or the HTML subset as real elements. The elements are built with render
 * functions from the parsed tree, never from the typed string, so nothing a body says can become
 * markup or script in the console. Links open in a new tab, without the console as referrer.
 */
export default defineComponent({
  name: 'AnnouncementBody',
  props: {
    body: { type: String, required: true },
  },
  setup(props) {
    const parsed = computed(() => parseBody(props.body))

    function draw(node: BodyNode, key: number): VNode | string {
      if (node.kind === 'text') return node.text
      const kids = node.children.map(draw)
      if (node.tag === 'a') {
        return h(
          'a',
          { key, href: node.href, target: '_blank', rel: 'noopener noreferrer nofollow' },
          kids,
        )
      }
      return h(node.tag, { key }, kids)
    }

    return () =>
      parsed.value.plain
        ? h(
            'div',
            { class: 'abody abody--plain', 'data-testid': 'announcement-body' },
            parsed.value.nodes.map(draw),
          )
        : h(
            'div',
            { class: 'abody', 'data-testid': 'announcement-body' },
            parsed.value.nodes.map(draw),
          )
  },
})
</script>

<style scoped>
.abody {
  line-height: var(--ds-line-height-relaxed);
  overflow-wrap: anywhere;
}

.abody--plain {
  white-space: pre-wrap;
}

.abody :deep(p) {
  margin: 0 0 var(--ds-space-2);
}

.abody :deep(h1),
.abody :deep(h2),
.abody :deep(h3),
.abody :deep(h4) {
  font-weight: 700;
  line-height: 1.25;
  margin: var(--ds-space-3) 0 var(--ds-space-1);
}

.abody :deep(h1) {
  font-size: 1.45em;
}

.abody :deep(h2) {
  font-size: 1.3em;
}

.abody :deep(h3) {
  font-size: 1.15em;
}

.abody :deep(h4) {
  font-size: 1.05em;
}

.abody :deep(ul),
.abody :deep(ol) {
  margin: 0 0 var(--ds-space-2);
  padding-left: var(--ds-space-5, 1.5rem);
}

.abody :deep(blockquote) {
  border-left: 3px solid currentColor;
  font-style: italic;
  margin: var(--ds-space-2) 0;
  opacity: 0.9;
  padding-left: var(--ds-space-3);
}

.abody :deep(code) {
  background: var(--game-ink-soft);
  border-radius: 4px;
  font-family: var(--ds-font-mono);
  padding: 0 4px;
}

.abody :deep(a) {
  color: var(--game-link);
}

.abody :deep(hr) {
  border: 0;
  border-top: 1px solid currentColor;
  margin: var(--ds-space-3) 0;
  opacity: 0.35;
}

.abody :deep(> :last-child) {
  margin-bottom: 0;
}
</style>
