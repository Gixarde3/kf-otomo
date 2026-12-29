# Shared components

The pieces every screen is built from. A screen composes these and the `--ds-*` tokens
in `src/theme/tokens.css`; it does not name a colour, a size or a one-off class for
something one of these already is. `tests/unit/design-tokens.spec.ts` fails on a colour
literal outside `tokens.css`.

To see every piece in each state, run `npm run dev:mock` and open
`/admin/styleguide`. That page exists only in mock mode and is not in a production build.

## Which one to use

| Need                                                 | Use                                                                      | Replaces                                                                    |
| ---------------------------------------------------- | ------------------------------------------------------------------------ | --------------------------------------------------------------------------- |
| A short status label: "draft", "root", "unpublished" | `StatusBadge`                                                            | the per-page `__badge` and `__chip` classes                                 |
| A status next to other text, in a table cell         | `StatusDot`                                                              |                                                                             |
| A label, a control, a hint and an error              | `FormField` with `TextInput`, `TextArea` or `SelectInput`                | the per-page `__field`, `__label`, `__hint`, `__input` and `__error` styles |
| A confirmation or a form in a modal                  | `Dialog`                                                                 | each dialog's own `IonModal`, header and button row                         |
| A message that goes away: "Saved", "Could not save"  | `useToast()` (drawn once by `ToastHost`)                                 | the per-page `__toast` and `__success` paragraphs and their timers          |
| Rows and columns                                     | `DataTable`                                                              |                                                                             |
| A destructive action that must be confirmed          | `ConfirmActionDialog` (`src/admin/`), with `require-text="live"` on LIVE | the per-page confirm dialogs                                                |
| Actions that cannot be taken back, together          | `DangerZone`, drawn only when the page has such an action                |                                                                             |
| A list with nothing in it                            | `EmptyState`                                                             |                                                                             |
| A failure with a retry                               | `ErrorPanel`                                                             |                                                                             |

## Status: four states

Health is one of four states, each with an icon, a shape, a colour and a label, so it reads
without colour (`StatusIcon` draws the shapes; `StatusDot` and `StatusBadge` use it):

| State         | `status`  | Shape                           | Use for                                            |
| ------------- | --------- | ------------------------------- | -------------------------------------------------- |
| Healthy       | `ok`      | green circle with a tick        | answering and ready                                |
| Degraded      | `warn`    | amber triangle                  | up but not ready; a real warning                   |
| Down          | `danger`  | red rounded square with a cross | not answering                                      |
| Not monitored | `neutral` | grey hollow circle              | nobody probes it (the Dashboard says "not probed") |

`info` is a note, not a health state. Amber is only ever Degraded or a genuine warning:
"unknown" is Not monitored, never amber. `StatusBadge` draws the shape for the three health
states and not for a neutral or info label (a role chip), unless `icon` says otherwise.

## Brand, theme and type

- `BrandLogo` is the otomo wordmark (`public/brand/`), with a lifted copy for dark. The
  gradient (`--ds-gradient-brand`) is an accent: the logo, the primary button, the thin
  active-nav bar. It is never a background wash.
- Light and dark are both first class. `src/theme/theme.ts` applies the stored choice
  (`localStorage` key `otomo.theme`) or the OS preference as `data-theme` and Ionic's
  `ion-palette-dark` class; `ThemeToggle` flips and stores it. `tokens.css` keys on those.
- Nunito (headings, the brand's voice) and Inter (dense data) come from
  `@fontsource-variable/*` and are bundled, so nothing loads from a CDN. Numbers that
  line up in columns use tabular numerals (`.ds-num`, and every `td`).
- `PageHeader` takes `updated-at` and renders "Updated hh:mm".

## Confirmations

Friction scales with risk. `ConfirmActionDialog` states the consequence, labels its button
with the action ("Close the game", never "OK"), and cannot be dismissed while its request is
in flight. On LIVE a severe action passes `require-text="live"`: the button stays locked
until "live" is typed. A page asks the environment with `envConfig().environment === 'live'`.
Maintenance (closing the game) and the update gate (refusing old clients) use it; rollback
and promote keep their own typed gate because they also show a diff.

## FormField

It generates the ids and hands the control what it needs, so a page cannot forget the
accessibility wiring:

```vue
<FormField
  v-slot="{ id, describedBy, invalid }"
  label="Reason"
  hint="Shown in the audit log."
  :error="problem"
  required
>
  <TextInput
    :id="id"
    v-model="reason"
    :aria-describedby="describedBy"
    :aria-invalid="invalid"
  />
</FormField>
```

The label points at the control. The hint and the error are announced with it, and the
error is announced politely as it appears. An error does not replace the hint, because the
person still needs it to fix the problem.

## Dialog

```vue
<Dialog :open="open" title="Roll back release" size="sm" :busy="pending" @close="open = false">
  <p>...</p>
  <template #actions>
    <IonButton fill="clear" @click="open = false">Cancel</IonButton>
    <IonButton color="danger" @click="confirm">Roll back</IonButton>
  </template>
</Dialog>
```

`size` is `sm` (a confirmation), `md` (a form, the default) or `lg` (a diff). While `busy`
the dialog cannot be dismissed by the backdrop or Escape: a request is in flight, and
closing would leave the person not knowing whether it happened. The page owns `open`;
`close` is a request, not something the dialog does to itself.

## Toasts

```ts
const toast = useToast()
toast.success('Draft saved.')
toast.error('Could not save: someone else saved this draft first.')
```

Call it from a component or from plain code. A success clears itself after 4 s and an
error after 9 s, because an error is the one a person may need to read twice. The same
message of the same kind is not stacked, and no more than four show at once.
`ToastHost` is mounted once, in `App.vue`; a page never renders it.

## Adding a token or a component

- A new colour, size or duration goes in `tokens.css`, in the light block and, if it is a
  colour, in both dark blocks. Nothing else defines one.
- A component takes its values from tokens only, and always renders text for a status, so
  meaning never rests on colour alone.
- Add it to `index.ts`, to the table above, and to the style guide page.
