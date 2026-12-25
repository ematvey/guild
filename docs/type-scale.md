# Type and icon scale

One scale, three roles. Every element that shows text belongs to one of
them. A view names a step; it never sets a size of its own.

The steps live in `packages/ui/src/theme.css` (`--text-3xs` … `--text-2xl`).
Mobile viewports (`<= 767 px`, matching `useIsMobile`) shift every step up
by four pixels, with `--ui-scale` scaling icons, spacing, and controls to
match. `body` carries `text-sm`, so an element that names no step still lands
on the scale. Guild uses three classes across every section, including
personal settings and organizational settings: UI text uses `text-sm` (14 px
default), content uses `text-base` (15 px default), and page titles use
`text-lg`, one step above content (17 px default). Appearance offers seven
fixed sizes, and Command/Control + and − step through them. Each size also
scales spacing, radii, icons, content column width and dialog widths through
the same UI scale, so controls and the grid keep their proportions.

| Role | Step | Icons | What belongs here |
|---|---|---|---|
| UI | `text-sm` | `size-4` control, `size-3.5` inline | Buttons, inputs, selects, menus, dialogs, sidebar rows, list rows, tool cards, settings, labels, metadata, toasts |
| Content | `text-base` | `size-4` | Chat messages, composer input, Markdown tables and code, generated UI text, and other reading content |
| Title | `text-lg` | `size-5` | Page titles, dialog titles, settings section headings, empty-state headings |

### Icon buttons

| Role | Box | Glyph | Where |
|---|---|---|---|
| Toolbar | `size-9` (36) | `size-4` | Header, sidebar chrome, dialog rows, list row actions |
| Composer | `size-8` (32) | `size-4` | Attach, send, approval mode, project chip, agent chip, context ring — one height for the whole row |
| Touch | `pointer-coarse:size-10` (40) | `size-4` | Added to both of the above |

Apple's minimum touch target is 44. The touch step closes most of that gap
without changing desktop density; the composer stays compact on a mouse.

## Rules

- **Prose is reading, chrome is chrome.** A paragraph the user reads for
  meaning takes `text-base`. A label, a control or a list row takes
  `text-sm`. This is the only distinction that matters at a glance.
- **Nothing sets a raw size.** No `text-[13px]`, no `font-size` in CSS, no
  `fontSize` prop. Relative sizes (`em`) are allowed only inside rendered
  markdown, where they follow the surrounding prose.
- **Icons follow their row.** An icon inside `text-sm` is `size-4` when it
  is a control and `size-3.5` when it sits in a line of text. An icon next
  to `text-base` prose is `size-4`.
- **Line height comes from the step** (`--text-*--line-height`). The one
  deliberate exception is the chat reading surface, which sets
  `leading-[1.85]` with generous paragraph spacing (`space-y-4`): prose in
  a conversation needs more vertical air than chrome does.
- **One icon set, one stroke weight.** Every surface uses **Hugeicons**
  (`@hugeicons/core-free-icons` rendered through `@guild/ui/components/icon`
  at stroke width `1.85`), sized strictly by the role table above.
- **Crisp Inter Variable rendering.** `packages/ui/src/theme.css` loads Inter
  Variable with both `wght` and `opsz` axes plus real variable italics
  (`standard.css` and `standard-italic.css`), uses standard weights (`400`
  body, `500` medium, `600` semibold/strong, `700` bold), enables optical
  sizing and UI OpenType features (`cv02`, `cv03`, `cv04`, `cv11`, `calt`),
  applies Inter's dynamic negative tracking per size step, and uses
  antialiased font smoothing.
- **No badges anywhere.** Bordered or filled badge/pill elements are
  forbidden across Work and Control Center; show status and metadata with
  plain muted or semantic text, a subtle status dot, or `·`-separated
  metadata.
- **The phone shifts the text and icon scale.** Mobile viewports (`<= 767 px`)
  add four pixels to each text step and six pixels to each line height, and
  `--ui-scale` scales icons, touch controls, and layout spacing to match.
- **Native window chrome does not scale.** The first row beside the macOS
  traffic lights and the Windows caption buttons keeps the Medium layout and
  text tokens at every Appearance size. On web without native window controls,
  that lock applies at desktop widths (`md:`) so mobile headers inherit the
  mobile font and icon scale.

## Adding an element

Pick the role, take the step and the icon size. If no role fits, the
element is probably doing two jobs — split it before adding a step.
