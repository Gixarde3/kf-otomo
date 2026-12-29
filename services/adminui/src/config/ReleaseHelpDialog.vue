<script setup lang="ts">
import { Dialog } from '@/components/ui'

/**
 * The "what does this do?" help for the release page, in the words the people using it
 * say. It explains the jargon the page still has to show (channel, release, settings
 * group) rather than hiding it, so what staff read here matches what they see in
 * Release history and in chat with engineers.
 */

defineProps<{ open: boolean }>()
const emit = defineEmits<{ close: [] }>()
</script>

<template>
  <Dialog :open="open" title="What does publishing a release do?" size="md" @close="emit('close')">
    <div class="help" data-testid="release-help">
      <p>
        A <strong>release</strong> is a snapshot of the game's settings and content files at one
        moment. Publishing it makes that snapshot what a <strong>channel</strong> serves.
      </p>

      <h3>Channels</h3>
      <ul>
        <li><strong>Test (dev)</strong>: only the team testing the game. Safe to experiment.</li>
        <li>
          <strong>Pre-release (staging)</strong>: testers on the next build. Real players are not
          affected.
        </li>
        <li>
          <strong>Live (real players)</strong>: what players get. You will be asked to type
          <code>live</code> before it is published.
        </li>
      </ul>

      <h3>The parts of the form</h3>
      <ul>
        <li>
          <strong>Settings to include</strong> (called <em>namespaces</em> elsewhere): each group of
          settings, such as announcements or weapon balance. Every group starts at its newest saved
          version. Choose an older version, or leave a group out, to publish something different.
        </li>
        <li>
          <strong>Content packs</strong>: downloadable content files. Checked packs are included.
        </li>
        <li>
          <strong>Release notes</strong>: a short description kept in Release history. It is filled
          in for you from what changed; edit it freely, or press <em>Use suggestion</em> to get it
          back.
        </li>
        <li>
          <strong>Oldest allowed game version</strong>: players on a game build older than this are
          asked to update. It is copied from what is live now. Leave it alone unless you mean to
          change who may play.
        </li>
      </ul>

      <h3>Can I undo it?</h3>
      <p>
        Yes. After publishing, <strong>Undo this release</strong> puts the channel back on the
        release it had before. Nothing is deleted: the undone release stays in Release history. Only
        administrators can undo; if you are not one, ask an administrator and give them the release
        number.
      </p>

      <h3>If something goes wrong</h3>
      <p>
        <em>"The channel has moved"</em> means someone else published while you were working. Review
        what they published, then publish again. Nothing was changed by your attempt.
      </p>
    </div>
    <template #actions>
      <button
        type="button"
        class="help__close"
        data-testid="release-help-close"
        @click="emit('close')"
      >
        Got it
      </button>
    </template>
  </Dialog>
</template>

<style scoped>
.help h3 {
  font-size: var(--ds-font-size-md);
  margin: var(--ds-space-4) 0 var(--ds-space-1);
}

.help p,
.help ul {
  margin: 0 0 var(--ds-space-2);
}

.help ul {
  padding-left: var(--ds-space-5);
}

.help li {
  margin-bottom: var(--ds-space-1);
}

.help__close {
  background: var(--ds-accent);
  border: 1px solid var(--ds-accent);
  border-radius: var(--ds-radius-sm);
  color: var(--ds-accent-contrast);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  min-height: 2.5rem;
  padding: var(--ds-space-2) var(--ds-space-5);
}
</style>
