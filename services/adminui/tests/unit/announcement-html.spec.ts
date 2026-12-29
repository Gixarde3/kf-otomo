import { describe, expect, it } from 'vitest'

import { bodyNotes, parseBody, safeLink, splitTags, type BodyNode } from '@/announcements/html'

/** The tree as compact text: tags in angle brackets, text as is. */
function show(nodes: BodyNode[]): string {
  return nodes
    .map((n) =>
      n.kind === 'text'
        ? n.text
        : `<${n.tag}${n.href ? ` ${n.href}` : ''}>${show(n.children)}</${n.tag}>`,
    )
    .join('')
}

describe('parseBody', () => {
  it('keeps a body without tags as plain text, line breaks and all', () => {
    const p = parseBody('Line one\nLine two  & more')
    expect(p.plain).toBe(true)
    expect(show(p.nodes)).toBe('Line one\nLine two  & more')
    // A lone < is not a tag.
    expect(parseBody('I <3 this, ping < 50').plain).toBe(true)
  })

  it('renders only the subset, maps aliases, and keeps unknown tags as their text', () => {
    const p = parseBody(
      '<div>A <b>bold</b> <i>it</i> <del>gone</del> <marquee>moving</marquee></div>',
    )
    expect(show(p.nodes)).toBe('<p>A <strong>bold</strong> <em>it</em> <s>gone</s> moving</p>')
    expect(p.ignored).toEqual(['marquee'])
  })

  it('drops script, style and their kin whole, attributes and all', () => {
    const p = parseBody(
      '<p>Hi</p><script>alert(1)</script><style>p{}</style><p onclick="x()">there</p>',
    )
    expect(show(p.nodes)).toBe('<p>Hi</p><p>there</p>')
    expect(p.dropped).toEqual(['script', 'style'])
  })

  it('links only http, https and mailto; anything else is its text', () => {
    const p = parseBody(
      '<a href="javascript:alert(1)">bad</a> <a href=\'https://x.test/a b\'>ok</a> <a href=mailto:a@b.c>mail</a>',
    )
    expect(show(p.nodes)).toBe('bad <a https://x.test/a%20b>ok</a> <a mailto:a@b.c>mail</a>')
    expect(p.unsafeLinks).toEqual(['javascript:alert(1)'])
    expect(safeLink('&#106;avascript:alert(1)')).toBeNull()
    expect(safeLink('data:text/html,x')).toBeNull()
  })

  it('builds lists, closes an unclosed item at the next, and ignores stray closers', () => {
    const p = parseBody('<ul><li>one<li>two</ul></b><ol><li>x</li></ol>')
    expect(show(p.nodes)).toBe('<ul><li>one</li><li>two</li></ul><ol><li>x</li></ol>')
  })

  it('decodes entities and collapses whitespace in markup', () => {
    const p = parseBody('<p>Fish &amp; chips\n   &lt;3 &#x2764;</p>')
    expect(show(p.nodes)).toBe('<p>Fish & chips <3 ❤</p>')
  })
})

describe('splitTags and notes', () => {
  it('takes a Tags line as chips, as a paragraph or a line of its own', () => {
    expect(splitTags('<p>Hi</p><p>Tags: Patch, event</p>')).toEqual({
      tags: ['patch', 'event'],
      body: '<p>Hi</p>',
    })
    expect(splitTags('Hello\nTags: news')).toEqual({ tags: ['news'], body: 'Hello' })
  })

  it('says in words what the game will not show', () => {
    const notes = bodyNotes(parseBody('<script>x</script><blink>b</blink><a href="ftp://x">f</a>'))
    expect(notes.join(' ')).toContain('<script>')
    expect(notes.join(' ')).toContain('<blink> is not supported')
    expect(notes.join(' ')).toContain('ftp://x')
  })
})
