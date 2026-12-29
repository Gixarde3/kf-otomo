import type { Page } from '@playwright/test'

/**
 * Two accessibility checks the e2e suite runs in the page itself, with no extra
 * dependency: every visible control has an accessible name, and visible text meets the WCAG 2.2
 * AA contrast minimum against what is behind it.
 *
 * What the contrast check can and cannot see. It reads each text element's computed colour and
 * walks up to the nearest ancestor with a solid background colour, blending any transparency on
 * the way, which is how this console paints (flat token colours, no text over pictures). It does
 * not see background images or gradients, text drawn over a sibling that overlaps it, or text
 * inside a closed shadow root; an element whose backdrop it cannot read is skipped and counted,
 * never guessed. A full engine such as axe-core covers those cases; this is the part that needs
 * nothing installed.
 *
 * WCAG exempts disabled controls and purely decorative text, so text inside `[disabled]` or
 * `[aria-disabled="true"]`, and text marked `aria-hidden`, is not judged.
 */

export interface UnnamedControl {
  /** The control, as a short description: tag, test id, class. */
  control: string
}

export interface LowContrast {
  /** Where the text is: tag, test id, class. */
  element: string
  /** The first words of the text. */
  text: string
  /** The measured ratio, two decimals. */
  ratio: number
  /** The ratio WCAG asks for at this size and weight: 4.5, or 3 for large text. */
  required: number
  colour: string
  background: string
}

export interface A11yReport {
  unnamed: UnnamedControl[]
  lowContrast: LowContrast[]
  /** Text elements judged, and ones skipped because their backdrop could not be read. */
  checked: number
  skipped: number
}

/** Runs both checks on what is on screen now (the visible Ionic page and any open dialog). */
export function auditPage(page: Page): Promise<A11yReport> {
  return page.evaluate(() => {
    const describe = (el: Element): string => {
      const id = el.getAttribute('data-testid')
      const cls = typeof el.className === 'string' ? el.className.trim().split(/\s+/)[0] : ''
      return `${el.tagName.toLowerCase()}${id ? `[data-testid=${id}]` : ''}${cls ? `.${cls}` : ''}`
    }

    const visible = (el: Element): boolean => {
      const box = el.getBoundingClientRect()
      if (box.width === 0 || box.height === 0) return false
      // Ionic keeps earlier pages in the DOM behind the current one, hidden.
      if (el.closest('.ion-page-hidden, .overlay-hidden, [hidden]')) return false
      const style = getComputedStyle(el)
      return style.visibility !== 'hidden' && style.display !== 'none'
    }

    const inert = (el: Element): boolean =>
      el.closest('[disabled], [aria-disabled="true"], [aria-hidden="true"], [inert]') !== null

    // ---------------------------------------------------------------- names
    const textOf = (el: Element | null): string =>
      (el?.textContent ?? '').replace(/\s+/g, ' ').trim()
    const nameOf = (el: Element): string => {
      const label = el.getAttribute('aria-label')
      if (label && label.trim()) return label
      const by = el.getAttribute('aria-labelledby')
      if (by) {
        const joined = by
          .split(/\s+/)
          .map((id) => textOf(document.getElementById(id)))
          .join(' ')
          .trim()
        if (joined) return joined
      }
      if (el.id) {
        const forLabel = document.querySelector(`label[for="${CSS.escape(el.id)}"]`)
        if (textOf(forLabel)) return textOf(forLabel)
      }
      const wrapping = el.closest('label')
      if (wrapping && textOf(wrapping)) return textOf(wrapping)
      const tag = el.tagName.toLowerCase()
      if (
        tag === 'button' ||
        tag === 'a' ||
        tag === 'ion-button' ||
        el.getAttribute('role') === 'button'
      ) {
        if (textOf(el)) return textOf(el)
        const img = el.querySelector('img[alt], svg[aria-label]')
        if (img) return img.getAttribute('alt') ?? img.getAttribute('aria-label') ?? ''
      }
      return el.getAttribute('title') ?? ''
    }

    const controls = document.querySelectorAll(
      'input:not([type=hidden]), select, textarea, button, a[href], ion-button, [role=button], [role=checkbox], [role=switch], [role=combobox], [role=tab]',
    )
    const unnamed: { control: string }[] = []
    for (const el of controls) {
      if (!visible(el)) continue
      // A native button inside an ion-button's light DOM is the same control; judge the host.
      if (el.tagName === 'BUTTON' && el.closest('ion-button') !== null) continue
      if (nameOf(el) === '') unnamed.push({ control: describe(el) })
    }

    // ---------------------------------------------------------------- contrast
    type RGBA = [number, number, number, number]
    const parse = (value: string): RGBA | null => {
      const m = value.match(/rgba?\(([^)]+)\)/)
      if (!m) return null
      const parts = m[1]
        .split(/[\s,/]+/)
        .filter(Boolean)
        .map(Number)
      return [parts[0], parts[1], parts[2], parts.length > 3 ? parts[3] : 1]
    }
    const over = (top: RGBA, under: RGBA): RGBA => {
      const a = top[3] + under[3] * (1 - top[3])
      if (a === 0) return [0, 0, 0, 0]
      const mix = (i: number) => (top[i] * top[3] + under[i] * under[3] * (1 - top[3])) / a
      return [mix(0), mix(1), mix(2), a]
    }
    const luminance = (c: RGBA): number => {
      const channel = (v: number) => {
        const s = v / 255
        return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4
      }
      return 0.2126 * channel(c[0]) + 0.7152 * channel(c[1]) + 0.0722 * channel(c[2])
    }
    /** Every colour named in a computed background-image (a gradient's stops, as rgb/rgba). */
    const stopsOf = (image: string): RGBA[] =>
      (image.match(/rgba?\([^)]+\)/g) ?? [])
        .map((stop) => parse(stop))
        .filter((c): c is RGBA => c !== null)

    /**
     * One painted layer of `style`: the colours that may show at any point of it. A flat colour
     * is one; a gradient is each of its stops over the colour beneath it (the worst stop is what
     * the text must still read against). Null for a picture (url()), which cannot be measured.
     */
    const layerOf = (style: CSSStyleDeclaration): RGBA[] | null | 'none' => {
      const flat = parse(style.backgroundColor)
      const image = style.backgroundImage
      if (image && image !== 'none') {
        if (image.includes('url(')) return null
        const stops = stopsOf(image)
        if (stops.length === 0) return null
        return flat && flat[3] > 0 ? stops.map((stop) => over(stop, flat)) : stops
      }
      return flat && flat[3] > 0 ? [flat] : 'none'
    }

    /**
     * Ionic draws a control's paint inside its shadow root, on the `native` part, with the host's
     * own text slotted over it. That part is the nearest layer behind such text.
     */
    const shadowPaint = (node: Element): CSSStyleDeclaration | null => {
      const native = node.shadowRoot?.querySelector('[part~="native"]')
      return native ? getComputedStyle(native) : null
    }

    /**
     * Every colour that may sit behind `el`, compositing each layer up to the first opaque one;
     * null when a picture is in the way. A gradient multiplies the candidates by its stops.
     */
    const backdrops = (el: Element): RGBA[] | null => {
      const layers: RGBA[][] = []
      const opaque = (layer: RGBA[]) => layer.every((c) => c[3] >= 1)
      for (let node: Element | null = el; node; node = node.parentElement) {
        for (const style of [shadowPaint(node), getComputedStyle(node)]) {
          if (style === null) continue
          const layer = layerOf(style)
          if (layer === null) return null
          if (layer === 'none') continue
          layers.push(layer)
          if (opaque(layer)) break
        }
        if (layers.length > 0 && opaque(layers[layers.length - 1])) break
      }
      // What shows through every layer: the canvas, white unless the root says otherwise.
      let base: RGBA = parse(getComputedStyle(document.documentElement).backgroundColor) ?? [
        255, 255, 255, 1,
      ]
      if (base[3] < 1) base = over(base, [255, 255, 255, 1])
      let candidates: RGBA[] = [base]
      for (const layer of layers.reverse()) {
        candidates = candidates.flatMap((under) => layer.map((top) => over(top, under)))
      }
      return candidates
    }
    const opacityOf = (el: Element): number => {
      let product = 1
      for (let node: Element | null = el; node; node = node.parentElement) {
        product *= Number(getComputedStyle(node).opacity)
      }
      return product
    }

    const lowContrast: {
      element: string
      text: string
      ratio: number
      required: number
      colour: string
      background: string
    }[] = []
    let checked = 0
    let skipped = 0
    const seen = new Set<Element>()
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT)
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const text = (node.textContent ?? '').trim()
      const el = node.parentElement
      if (!text || !el || seen.has(el)) continue
      seen.add(el)
      if (!visible(el) || inert(el)) continue
      const style = getComputedStyle(el)
      const fg = parse(style.color)
      const behind = backdrops(el)
      if (!fg || !behind || behind.length === 0) {
        skipped += 1
        continue
      }
      checked += 1
      // The worst of the backdrops the text may sit on: a gradient's darkest or lightest stop.
      let ratio = Infinity
      let bg = behind[0]
      for (const candidate of behind) {
        const ink = over([fg[0], fg[1], fg[2], fg[3] * opacityOf(el)], candidate)
        const [hi, lo] = [luminance(ink), luminance(candidate)].sort((a, b) => b - a)
        const r = (hi + 0.05) / (lo + 0.05)
        if (r < ratio) {
          ratio = r
          bg = candidate
        }
      }
      const size = parseFloat(style.fontSize)
      const bold = Number(style.fontWeight) >= 700
      const large = size >= 24 || (bold && size >= 18.66)
      const required = large ? 3 : 4.5
      if (ratio + 0.005 < required) {
        lowContrast.push({
          element: describe(el),
          text: text.slice(0, 40),
          ratio: Math.round(ratio * 100) / 100,
          required,
          colour: style.color,
          background: `rgb(${bg.slice(0, 3).map(Math.round).join(', ')})`,
        })
      }
    }
    return { unnamed, lowContrast, checked, skipped }
  })
}
