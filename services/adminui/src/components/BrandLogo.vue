<script setup lang="ts">
/**
 * The otomo wordmark, in the variant that reads on the current theme.
 *
 * Both variants are in the DOM and CSS picks one from `data-theme`, so a theme
 * toggle swaps the logo with no script and no flash. The gradient blue of the
 * original is 3.1:1 on the dark background, so dark gets a lifted copy of the
 * gradient (at least 6.6:1). `srcset` serves the 2x file on a dense screen.
 * Sizes: `sidebar` is 32px tall, `login` is 56px tall; the files are the 32, 64
 * and 128 pixel-high derivatives in `public/brand/`.
 */

defineProps<{ size?: 'sidebar' | 'login' }>()

const base = `${import.meta.env.BASE_URL}brand/`
</script>

<template>
  <span class="brand-logo" :class="`brand-logo--${size ?? 'sidebar'}`" data-testid="brand-logo">
    <img
      class="brand-logo__img brand-logo__img--light"
      :src="`${base}otomo-wordmark-h${size === 'login' ? 64 : 32}.png`"
      :srcset="
        size === 'login'
          ? `${base}otomo-wordmark-h64.png 1x, ${base}otomo-wordmark-h128.png 2x`
          : `${base}otomo-wordmark-h32.png 1x, ${base}otomo-wordmark-h64.png 2x`
      "
      alt="otomo"
    />
    <img
      class="brand-logo__img brand-logo__img--dark"
      :src="`${base}otomo-wordmark-dark-h${size === 'login' ? 64 : 32}.png`"
      :srcset="
        size === 'login'
          ? `${base}otomo-wordmark-dark-h64.png 1x, ${base}otomo-wordmark-dark-h128.png 2x`
          : `${base}otomo-wordmark-dark-h32.png 1x, ${base}otomo-wordmark-dark-h64.png 2x`
      "
      alt=""
      aria-hidden="true"
    />
  </span>
</template>

<style>
.brand-logo {
  display: inline-flex;
  line-height: 0;
}

.brand-logo--sidebar .brand-logo__img {
  height: 28px;
  width: auto;
}

.brand-logo--login .brand-logo__img {
  height: 48px;
  width: auto;
}

.brand-logo__img--dark {
  display: none;
}

:root[data-theme='dark'] .brand-logo__img--light,
:root.ion-palette-dark .brand-logo__img--light {
  display: none;
}

:root[data-theme='dark'] .brand-logo__img--dark,
:root.ion-palette-dark .brand-logo__img--dark {
  display: block;
}
</style>
