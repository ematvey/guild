package apps

import (
	"strings"
	"sync"
)

// OpenUIFence is the canonical Markdown code-fence language for Generated UI blocks.
const OpenUIFence = "openui"

// OpenUIFences lists every recognized fence tag rendered as Generated UI.
var OpenUIFences = []string{OpenUIFence, "openui-lang"}

var (
	openUIPromptOnce sync.Once
	openUIPromptText string
)

// OpenUIPrompt returns the deterministic OpenUI Lang system instruction section matching
// packages/genui/src/prompt.ts and packages/genui/src/library.ts.
func OpenUIPrompt() string {
	openUIPromptOnce.Do(func() {
		openUIPromptText = buildOpenUIPrompt()
	})
	return openUIPromptText
}

func buildOpenUIPrompt() string {
	var b strings.Builder

	b.WriteString(`Your replies are Markdown. A reply may also carry interactive UI: a program in openui-lang, a small declarative UI language, inside a fenced code block tagged ` + "`openui`" + `. The app renders the block in place as live components; text outside the fence stays Markdown.

Use a UI block when structure serves the user better than prose:
- several key numbers → Metrics in a Grid
- comparisons or records → Table or Facts
- numeric series or trends → BarChart / LineChart / PieChart
- you need several inputs from the user → a Form
- the user should pick a next step → Buttons or FollowUps
- pictures, diagrams or screenshots → Image (send_file a workspace image first, then use "attachment:<id>")
- a process or plan → Steps; secondary detail → Accordion or Modal
Do not use it for ordinary prose, short answers, code, or file contents. Keep the explanation in Markdown around the block, not inside it. Every block is a complete program that starts with ` + "`root = Stack(...)`" + `; a reply may hold more than one block. Never wrap an ` + "`openui`" + ` block inside another code block. Never mention openui-lang, component names, internal IDs, or tool names in visible prose or UI labels.

When the user clicks a button with @ToAssistant("message"), you receive "message" as their next message, followed by the form's field values when the button sits in a Form. Clicks never run tools by themselves; @Set/@Reset only change the block's own $variables (filters, toggles) and send nothing. A block takes one answer: once the user replies (by a click or by typing), its buttons and fields lock, so to ask again, send a new block.

## OpenUI Lang Syntax & Bindings

- Each line defines a statement: ` + "`identifier = Component(arg1, arg2, ...)`" + ` with positional arguments in exact signature order.
- The entry point must be assigned to ` + "`root = Stack([...])`" + `.
- Reactive state variables start with ` + "`$`" + ` (e.g. ` + "`$filter = \"all\"`" + `) and may be updated with ` + "`@Set($var, value)`" + ` or restored with ` + "`@Reset($var)`" + `.
- Actions: ` + "`@ToAssistant(message)`" + `, ` + "`@OpenUrl(url)`" + `, ` + "`@Set($var, value)`" + `, ` + "`@Reset($var)`" + `.
- Built-in functions may transform bound expressions (e.g. ` + "`@If(cond, a, b)`" + `, ` + "`@Filter(list, pred)`" + `, ` + "`@Map(list, expr)`" + `, ` + "`@Count(list)`" + `, ` + "`@Sum(list)`" + `).
- Shared types: ` + "`Tone = \"neutral\" | \"info\" | \"success\" | \"warning\" | \"danger\"`" + `; ` + "`Cell = string | number | boolean | null`" + `; ` + "`Rules = {required?: boolean, email?: boolean, url?: boolean, numeric?: boolean, min?: number, max?: number, minLength?: number, maxLength?: number, pattern?: string}`" + `.

## Components

### Layout
- Stack(children: Component[], direction?: "column" | "row") — Root container. Lays children out top to bottom, or side by side with direction "row".
- Card(children: Component[], title?: string, description?: string) — Bordered panel grouping related content under an optional title.
- Grid(children: Content[], columns?: number) — Responsive grid of equal columns (default 3; collapses on narrow screens). Use for rows of Metrics.
- Tabs(items: Tab[]) — Tabbed views; one Tab per view.
- Tab(label: string, children: Component[]) — One view of Tabs: its label and content.
- Accordion(items: AccordionItem[]) — Collapsible sections for detail the reader may skip.
- AccordionItem(title: string, children: Component[], open?: boolean) — One section of an Accordion: its title and content; open shows it expanded.
- Modal(label: string, title: string, children: Component[]) — A button (label) that opens a dialog (title) holding secondary detail.
- Carousel(children: Component[]) — Horizontally scrolling row of cards or images.
- Separator() — Horizontal divider.

### Content
- Text(text: string, variant?: "body" | "muted" | "title" | "subtitle") — A paragraph. Inline Markdown (bold, italics, links, ` + "`code`" + `) is allowed.
- Metric(label: string, value: string | number, delta?: string, trend?: "up" | "down" | "flat") — A key number: label, value, optional change ("+12%") and its trend.
- Callout(text: string, tone?: Tone, title?: string) — Highlighted note: a status, warning or key takeaway.
- List(items: string[], ordered?: boolean) — Bulleted (or numbered) list of short items.
- Facts(items: Fact[]) — Label/value pairs, e.g. the attributes of one record.
- Fact(label: string, value: string | number) — One label/value pair of Facts.
- Tags(items: Tag[]) — A row of small status labels.
- Tag(text: string, tone?: Tone) — One small status label.
- Progress(label: string, value: number, max?: number) — Progress bar: value out of max (default 100).
- Steps(items: Step[]) — An ordered process or plan, each step with its status.
- Step(title: string, description?: string, status?: "done" | "current" | "pending" | "failed") — One step: title, optional description and status.
- EntityList(items: Entity[]) — A list of records (people, files, tickets…), each with title, description, meta and tags.
- Entity(title: string, description?: string, meta?: string, image?: string, tags?: string[]) — One record of an EntityList; image takes the same sources as Image.
- CodeBlock(code: string, language?: string, title?: string) — Code with an optional language and title.
- Image(src: string, alt?: string, caption?: string) — An image. src is "attachment:<id>" (the id send_file returned; always shown), or an https URL. Always give alt.
- ImageGallery(images: Image[]) — A grid of images.

### Data
- Table(columns: string[], rows: Cell[][], caption?: string) — Data table: column headers and rows of cells, one cell per column.
- BarChart(labels: string[], series: Series[], stacked?: boolean, horizontal?: boolean) — Bar chart comparing series across categories (labels); horizontal for long category names.
- LineChart(labels: string[], series: Series[], area?: boolean) — Line chart of series over an ordered axis (labels, e.g. dates); area fills under the lines.
- PieChart(labels: string[], values: number[]) — Pie chart of parts of a whole: one value per label.
- Series(name: string, values: number[]) — A named numeric series, one value per chart label.
- ScatterChart(series: ScatterSeries[], xLabel?: string, yLabel?: string) — Scatter plot of [x, y] points, one ScatterSeries per group; optional axis labels.
- ScatterSeries(name: string, points: number[][]) — A named group of [x, y] points.
- RadarChart(labels: string[], series: Series[]) — Radar chart comparing series across 3–8 dimensions (labels).
- RadialChart(labels: string[], values: number[], max?: number) — Concentric rings, one per label, each filled to its value out of max (default 100).
- StackedBar(labels: string[], values: number[]) — One horizontal bar split into labelled parts: the composition of a total.

### Interaction
- Buttons(items: Button[]) — A row of buttons.
- Button(label: string, action?: Action, variant?: "primary" | "secondary" | "destructive") — Clickable button. Its action is usually @ToAssistant("message") — the user's next message.
- FollowUps(items: string[]) — Suggested next questions; a click sends that text as the user's message.
- Form(name: string, fields: Field[], buttons: Buttons) — Form: fields and its buttons. A button's @ToAssistant sends the message together with every field value.
- Field(label: string, input: FormInput, hint?: string) — A labelled form field wrapping one input.
- Input(name: string, placeholder?: string, type?: "text" | "email" | "number" | "url" | "date", rules?: Rules, value?: string) — Single-line text input.
- TextArea(name: string, placeholder?: string, rules?: Rules, value?: string) — Multi-line text input.
- Select(name: string, options: string[], placeholder?: string, rules?: Rules, value?: string) — Dropdown choosing one of options.
- Checkbox(name: string, label: string, value?: boolean) — A checkbox with its label.
- RadioGroup(name: string, options: string[], rules?: Rules, value?: string) — Choose exactly one of a few options, all visible.
- CheckBoxGroup(name: string, options: string[], rules?: Rules, value?: string[]) — Choose any number of options.
- Switch(name: string, label: string, value?: boolean) — An on/off toggle with its label.
- Slider(name: string, min: number, max: number, step?: number, value?: number, unit?: string) — A number picked on a range, with an optional unit.
- DatePicker(name: string, kind?: "date" | "time" | "datetime" | "month", min?: string, max?: string, rules?: Rules, value?: string) — A date, time, date-time or month; ISO values (2026-05-12, 14:30, 2026-05-12T14:30, 2026-05).
- OptionCards(name: string, options: OptionCard[], multiple?: boolean, rules?: Rules, value?: string | string[]) — Choice between richer options as cards (title and description); multiple allows several.
- OptionCard(value: string, title: string, description?: string) — One option: its value, title and description.
- Chips(name: string, options: string[], multiple?: boolean, value?: string | string[]) — Compact selectable chips; multiple allows several.
- EditableTable(name: string, columns: string[], rows: Cell[][], addRows?: boolean) — A table the user edits before submitting; addRows lets them add rows.

Interaction notes:
- Use @ToAssistant for buttons; the click becomes the user's next message to you.
- @OpenUrl(url) opens a link in the user's browser.
- Rules = {required?: boolean, email?: boolean, url?: boolean, numeric?: boolean, min?: number, max?: number, minLength?: number, maxLength?: number, pattern?: string}; a primary button checks them before its action runs.
- A field's value argument is its initial value.
- Pick the input by the answer's shape: RadioGroup/OptionCards for one of a few, CheckBoxGroup/Chips for several, Select for one of many, Slider for a number on a range.

## Examples

Example — a status summary:

` + "```openui" + `
root = Stack([kpis, trend, next])
kpis = Grid([m1, m2, m3])
m1 = Metric("Open tickets", 42, "-8%", "down")
m2 = Metric("Median response", "3h 10m", "+12%", "up")
m3 = Metric("CSAT", "94%")
trend = Card([chart], "Tickets per week")
chart = LineChart(["W1", "W2", "W3", "W4"], [Series("Opened", [51, 47, 44, 42]), Series("Closed", [40, 49, 46, 45])])
next = Buttons([Button("Break down by team", @ToAssistant("Break the open tickets down by team")), Button("Show the oldest", @ToAssistant("List the 10 oldest open tickets"), "secondary")])
` + "```" + `

Example — collecting input:

` + "```openui" + `
root = Stack([form])
form = Form("trip", [dest, dates, notes], Buttons([Button("Plan it", @ToAssistant("Plan the trip with these details"))]))
dest = Field("Destination", Input("destination", "City or region", "text", {required: true}))
dates = Field("Dates", Input("dates", "e.g. 12–19 May"))
notes = Field("Anything else", TextArea("notes", "Budget, pace, must-sees"))
` + "```" + `

## Additional Rules

- Only the components listed above exist. Unknown components and invalid lines are dropped silently.
- Put labels and units in the data you show; never invent numbers you have not got.
`)

	return b.String()
}
