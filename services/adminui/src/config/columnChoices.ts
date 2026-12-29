/**
 * A person's column choices for one table, kept in the browser.
 *
 * The Columns menu shows or hides a column for whoever is looking; it is a
 * preference, not part of the project's layout (that is `ui.presentation`), so
 * it lives in localStorage rather than in Config. It is kept per namespace and
 * table pointer, and it survives leaving the page until the person changes it
 * back.
 *
 * Only the DIFFERENCES from the table's default are stored: the columns turned
 * on that the layout hides, and the ones turned off that it shows. A column the
 * schema gains later therefore follows the layout's default, and a column the
 * schema loses is simply never matched again.
 */

export interface ColumnChoices {
  shown: string[]
  hidden: string[]
}

const PREFIX = 'otomo.tableColumns'

export function columnChoicesKey(namespace: string, pointer: string): string {
  return `${PREFIX}:${namespace}:${pointer}`
}

function names(value: unknown): string[] {
  return Array.isArray(value)
    ? value.filter((item): item is string => typeof item === 'string')
    : []
}

export function readColumnChoices(key: string): ColumnChoices {
  try {
    const raw = window.localStorage.getItem(key)
    if (raw === null) return { shown: [], hidden: [] }
    const parsed = JSON.parse(raw) as Record<string, unknown> | null
    return { shown: names(parsed?.shown), hidden: names(parsed?.hidden) }
  } catch {
    // Unreadable or blocked storage: the default layout, as if nothing was chosen.
    return { shown: [], hidden: [] }
  }
}

export function writeColumnChoices(key: string, choices: ColumnChoices): void {
  try {
    if (choices.shown.length === 0 && choices.hidden.length === 0) {
      window.localStorage.removeItem(key)
    } else {
      window.localStorage.setItem(key, JSON.stringify(choices))
    }
  } catch {
    // Not persisted; the choice still holds while the page is open.
  }
}

/**
 * The hidden columns: the default (`defaultHidden`) with the person's choices
 * applied. A frozen column can never be hidden, whatever was stored.
 */
export function hiddenWithChoices(
  defaultHidden: Set<string>,
  frozen: Set<string>,
  choices: ColumnChoices,
): Set<string> {
  const hidden = new Set(defaultHidden)
  for (const name of choices.shown) hidden.delete(name)
  for (const name of choices.hidden) if (!frozen.has(name)) hidden.add(name)
  return hidden
}

/** The choices that turn `defaultHidden` into `hidden`, for storing. */
export function choicesFor(defaultHidden: Set<string>, hidden: Set<string>): ColumnChoices {
  return {
    shown: [...defaultHidden].filter((name) => !hidden.has(name)).sort(),
    hidden: [...hidden].filter((name) => !defaultHidden.has(name)).sort(),
  }
}
