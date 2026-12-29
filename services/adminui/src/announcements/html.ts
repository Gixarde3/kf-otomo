/**
 * An announcement body as a game renders it: plain text, or a small HTML subset.
 *
 * The subset is the one a game client (`Scripts/Menu/AnnouncementHtml.cs`) and its landing
 * site render, and the one docs/reference/namespace-presets.md now names:
 *
 *   p, div, br, b, strong, i, em, u, s, del, strike, code, a href (http, https and mailto only),
 *   ul, ol, li, h1-h4, blockquote, hr. The content of script, style, template, iframe, object and
 *   noscript is dropped whole; any other tag is ignored and its text kept. A body with no tags is
 *   plain text and keeps its line breaks.
 *
 * This module parses a body into a small tree of those elements and nothing else, by the same
 * tokenising rules as the game's renderer, so the admin website's preview shows what a player sees.
 * The tree is drawn by AnnouncementBody.vue with render functions: nothing typed here ever reaches
 * the page as markup (there is no v-html), so a body cannot run script in the console either.
 */

export type BodyNode =
  { kind: 'text'; text: string } | { kind: 'el'; tag: BodyTag; href?: string; children: BodyNode[] }

export type BodyTag =
  | 'p'
  | 'br'
  | 'hr'
  | 'strong'
  | 'em'
  | 'u'
  | 's'
  | 'code'
  | 'h1'
  | 'h2'
  | 'h3'
  | 'h4'
  | 'a'
  | 'ul'
  | 'ol'
  | 'li'
  | 'blockquote'

export interface ParsedBody {
  /** True when the body has no tags: show it as text with its line breaks. */
  plain: boolean
  nodes: BodyNode[]
  /** Tags the game ignores (their text stays), lower case, each once. */
  ignored: string[]
  /** Tags whose whole content the game drops. */
  dropped: string[]
  /** Links the game will not open (not http, https or mailto). */
  unsafeLinks: string[]
}

const TAG = /<(\/?)([a-zA-Z][a-zA-Z0-9]*)([^>]*)>|<!--[\s\S]*?-->/g
const ANY_TAG = /<\s*\/?\s*[a-zA-Z][^>]*>/
const HREF = /href\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/i
const DROPPED = new Set(['script', 'style', 'template', 'iframe', 'object', 'noscript'])

const ALIAS: Record<string, BodyTag> = {
  p: 'p',
  div: 'p',
  b: 'strong',
  strong: 'strong',
  i: 'em',
  em: 'em',
  u: 'u',
  s: 's',
  del: 's',
  strike: 's',
  code: 'code',
  h1: 'h1',
  h2: 'h2',
  h3: 'h3',
  h4: 'h4',
  a: 'a',
  ul: 'ul',
  ol: 'ol',
  li: 'li',
  blockquote: 'blockquote',
}

/** Whether a body is (meant as) HTML rather than plain text, by the game's own test. */
export function looksLikeMarkup(body: string): boolean {
  return body !== '' && (ANY_TAG.test(body) || body.includes('<!--'))
}

/** The link target if the game would open it (http, https, mailto), else null. */
export function safeLink(raw: string): string | null {
  const href = decodeEntities(raw).trim()
  if (href === '') return null
  try {
    const url = new URL(href)
    return url.protocol === 'http:' || url.protocol === 'https:' || url.protocol === 'mailto:'
      ? url.href
      : null
  } catch {
    return null
  }
}

const ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: ' ',
}

/** The HTML entities a body can carry, decoded, as the game's WebUtility.HtmlDecode does. */
export function decodeEntities(text: string): string {
  return text.replace(/&(#x[0-9a-f]+|#\d+|[a-z]+);/gi, (whole, name: string) => {
    if (name[0] === '#') {
      const code =
        name[1] === 'x' || name[1] === 'X'
          ? parseInt(name.slice(2), 16)
          : parseInt(name.slice(1), 10)
      return Number.isFinite(code) && code > 0 && code <= 0x10ffff
        ? String.fromCodePoint(code)
        : whole
    }
    return ENTITIES[name.toLowerCase()] ?? whole
  })
}

/** Parses a body into the subset's tree. Unclosed elements are closed at the end; stray closers are ignored. */
export function parseBody(body: string): ParsedBody {
  const ignored = new Set<string>()
  const dropped = new Set<string>()
  const unsafeLinks: string[] = []
  if (!looksLikeMarkup(body)) {
    return {
      plain: true,
      nodes:
        body === ''
          ? []
          : [{ kind: 'text', text: decodeEntities(body.replace(/\r\n/g, '\n')).trim() }],
      ignored: [],
      dropped: [],
      unsafeLinks: [],
    }
  }

  const root: BodyNode = { kind: 'el', tag: 'p', children: [] }
  const stack: Extract<BodyNode, { kind: 'el' }>[] = [root as Extract<BodyNode, { kind: 'el' }>]
  let dropDepth = 0
  let dropTag: string | null = null
  let pos = 0

  const top = () => stack[stack.length - 1]
  const text = (raw: string) => {
    if (dropDepth > 0 || raw === '') return
    const t = decodeEntities(raw).replace(/\s+/g, ' ')
    if (t === '') return
    const kids = top().children
    const last = kids[kids.length - 1]
    if (last !== undefined && last.kind === 'text') last.text += t
    else kids.push({ kind: 'text', text: t })
  }
  const open = (tag: BodyTag, href?: string) => {
    const el: Extract<BodyNode, { kind: 'el' }> = { kind: 'el', tag, children: [] }
    if (href !== undefined) el.href = href
    top().children.push(el)
    stack.push(el)
  }
  const close = (tag: BodyTag) => {
    // Close up to the nearest open element of this tag; a closer with nothing open is ignored.
    for (let i = stack.length - 1; i > 0; i--) {
      if (stack[i].tag === tag) {
        stack.length = i
        return
      }
    }
  }
  const leaf = (tag: BodyTag) => top().children.push({ kind: 'el', tag, children: [] })

  for (const m of body.matchAll(TAG)) {
    text(body.slice(pos, m.index))
    pos = (m.index ?? 0) + m[0].length
    if (m[0].startsWith('<!--')) continue
    const closing = m[1] === '/'
    const name = m[2].toLowerCase()
    const attrs = m[3] ?? ''

    if (DROPPED.has(name)) {
      dropped.add(name)
      if (!closing && !attrs.trimEnd().endsWith('/')) {
        if (dropDepth === 0) dropTag = name
        if (name === dropTag) dropDepth++
      } else if (closing && name === dropTag && dropDepth > 0) dropDepth--
      continue
    }
    if (dropDepth > 0) continue

    if (name === 'br') {
      if (!closing) leaf('br')
      continue
    }
    if (name === 'hr') {
      if (!closing) leaf('hr')
      continue
    }
    const tag = ALIAS[name]
    if (tag === undefined) {
      ignored.add(name)
      continue
    }
    if (closing) {
      close(tag)
      continue
    }
    if (tag === 'a') {
      const hm = HREF.exec(attrs)
      const raw = hm === null ? '' : (hm[1] ?? hm[2] ?? hm[3] ?? '')
      const link = safeLink(raw)
      if (link === null) {
        if (raw !== '') unsafeLinks.push(raw)
        continue // the game shows the text without a link
      }
      open('a', link)
      continue
    }
    if (tag === 'li' && top().tag === 'li') close('li') // an unclosed <li> ends at the next
    open(tag)
  }
  text(body.slice(pos))

  return {
    plain: false,
    nodes: root.kind === 'el' ? trimNodes(root.children) : [],
    ignored: [...ignored].sort(),
    dropped: [...dropped].sort(),
    unsafeLinks,
  }
}

/** Drops whitespace-only text between blocks, as a renderer collapsing whitespace would show it. */
function trimNodes(nodes: BodyNode[]): BodyNode[] {
  const out: BodyNode[] = []
  for (const n of nodes) {
    if (n.kind === 'text') {
      if (n.text.trim() !== '') out.push(n)
      else if (out.length > 0) out.push(n)
      continue
    }
    out.push({ ...n, children: trimNodes(n.children) })
  }
  while (out.length > 0) {
    const last = out[out.length - 1]
    if (last.kind === 'text' && last.text.trim() === '') out.pop()
    else break
  }
  return out
}

/** "Tags: a, b" as its own paragraph or line, which a news page shows as chips. */
const TAGS_LINE = /<p>\s*tags:\s*([^<]+?)\s*<\/p>|^[ \t]*tags:[ \t]*([^<\r\n]+?)[ \t]*$/gim

/** A body's chip tags (from a "Tags: a, b" line) and the body without that line. */
export function splitTags(body: string): { tags: string[]; body: string } {
  const tags: string[] = []
  const rest = body.replace(TAGS_LINE, (_whole, a?: string, b?: string) => {
    for (const t of (a ?? b ?? '').split(',')) {
      const tag = t.trim().toLowerCase()
      if (tag !== '' && !tags.includes(tag)) tags.push(tag)
    }
    return ''
  })
  return { tags, body: rest.trim() }
}

/** Plain-language notes on what the game will not show as written, for the editor. */
export function bodyNotes(parsed: ParsedBody): string[] {
  const notes: string[] = []
  if (parsed.dropped.length > 0) {
    notes.push(
      `Players will not see anything inside ${parsed.dropped.map((t) => `<${t}>`).join(', ')}.`,
    )
  }
  if (parsed.ignored.length > 0) {
    notes.push(
      `${parsed.ignored.map((t) => `<${t}>`).join(', ')} ${parsed.ignored.length === 1 ? 'is' : 'are'} not supported: only the text shows.`,
    )
  }
  for (const link of parsed.unsafeLinks.slice(0, 3)) {
    notes.push(
      `The link "${link}" will not open in the game: only http, https and mailto links do.`,
    )
  }
  return notes
}
