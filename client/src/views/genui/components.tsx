// The React side of the Generated UI library: one renderer per component
// of `./spec`, drawn with the app's own kit and theme tokens. Children
// arrive as parsed element nodes and render through `renderNode`.

import { useContext, useEffect, useMemo, useState } from "react";
import Markdown from "react-markdown";
import remarkGfm from "remark-gfm";
import { ArrowDownRight01Icon, ArrowRight02Icon, ArrowUpRight01Icon, Tick02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import {
  FormNameContext,
  FormValidationContext,
  parseStructuredRules,
  useCreateFormValidation,
  useFormName,
  useFormValidation,
  useIsStreaming,
  useStateField,
  useTriggerAction,
  type ComponentRenderer,
} from "@openuidev/react-lang";
import {
  Bar,
  BarChart,
  CartesianGrid,
  Cell,
  Line,
  LineChart,
  Area,
  AreaChart,
  Pie,
  PieChart,
  XAxis,
  YAxis,
} from "recharts";
import { genuiLibrary, type GenuiComponentName, type GenuiProps } from "./spec";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { Textarea } from "@guild/ui/components/textarea";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "@guild/ui/components/chart";
import { MD_CLASS, chatUrlTransform, mdComponents } from "../markdown";
import { GenuiAnswerContext, GenuiInertContext, answeredBy } from "./actions";
import * as More from "./components-more";
import { FadeText } from "@guild/ui/components/fade-text";

type R<N extends GenuiComponentName> = ComponentRenderer<GenuiProps<N>>;
type Tone = "neutral" | "info" | "success" | "warning" | "danger";

const CALLOUT_ACCENT: Record<Tone, { border: string; title: string }> = {
  neutral: { border: "border-l-border", title: "text-foreground" },
  info: { border: "border-l-sky-500/70", title: "text-sky-700 dark:text-sky-300" },
  success: { border: "border-l-emerald-500/70", title: "text-emerald-700 dark:text-emerald-300" },
  warning: { border: "border-l-amber-500/70", title: "text-amber-700 dark:text-amber-300" },
  danger: { border: "border-l-destructive/75", title: "text-destructive" },
};

const TAG_TEXT: Record<Tone, string> = {
  neutral: "text-muted-foreground",
  info: "text-sky-700 dark:text-sky-300",
  success: "text-emerald-700 dark:text-emerald-300",
  warning: "text-amber-700 dark:text-amber-300",
  danger: "text-destructive",
};

const SERIES_COLORS = ["--chart-1", "--chart-2", "--chart-3", "--chart-4", "--chart-5", "--chart-6"];
const seriesColor = (i: number) => `var(${SERIES_COLORS[i % SERIES_COLORS.length]})`;

const Stack: R<"Stack"> = ({ props, renderNode }) => (
  <div className={props.direction === "row" ? "flex flex-wrap items-start gap-4" : "flex flex-col gap-5"}>
    {renderNode(props.children)}
  </div>
);

const Card: R<"Card"> = ({ props, renderNode }) => (
  <section className="flex min-w-0 flex-1 flex-col gap-3.5 rounded-xl bg-muted/30 px-5 py-4 text-card-foreground">
    {(props.title || props.description) && (
      <header className="space-y-0.5">
        {props.title && <h3 className="text-sm font-medium text-foreground">{props.title}</h3>}
        {props.description && <p className="text-sm text-muted-foreground">{props.description}</p>}
      </header>
    )}
    {renderNode(props.children)}
  </section>
);

const Grid: R<"Grid"> = ({ props, renderNode }) => {
  const columns = Math.min(Math.max(Math.round(props.columns ?? 3), 1), 6);
  return (
    <div
      className="grid grid-cols-1 gap-4 sm:grid-cols-[repeat(var(--genui-cols),minmax(0,1fr))]"
      style={{ ["--genui-cols" as string]: columns }}
    >
      {renderNode(props.children)}
    </div>
  );
};

const Tabs: R<"Tabs"> = ({ props, renderNode }) => {
  const [active, setActive] = useState(0);
  const items = props.items as unknown as { props: { label: string; children: unknown } }[];
  const current = Math.min(active, Math.max(items.length - 1, 0));
  return (
    <div className="flex flex-col gap-4">
      <div role="tablist" className="flex flex-wrap gap-1 border-b border-border">
        {items.map((tab, i) => (
          <button
            key={i}
            type="button"
            role="tab"
            aria-selected={i === current}
            onClick={() => setActive(i)}
            className={`-mb-px border-b-2 px-3 py-1.5 text-base transition-colors ${
              i === current
                ? "border-foreground font-medium text-foreground"
                : "border-transparent text-muted-foreground hover:text-foreground"
            }`}
          >
            {tab.props?.label}
          </button>
        ))}
      </div>
      {items[current] && <div className="flex flex-col gap-4">{renderNode(items[current].props.children)}</div>}
    </div>
  );
};

// Tab renders through Tabs; standing alone it shows its content.
const Tab: R<"Tab"> = ({ props, renderNode }) => (
  <div className="flex flex-col gap-4">{renderNode(props.children)}</div>
);

const Separator: R<"Separator"> = () => <hr className="border-border" />;

const TEXT_CLASS = {
  body: "text-base",
  muted: "text-base text-muted-foreground",
  title: "text-base font-semibold text-foreground",
  subtitle: "text-base font-medium text-foreground",
} as const;

const Text: R<"Text"> = ({ props }) => (
  <div className={`${MD_CLASS} ${TEXT_CLASS[props.variant ?? "body"]} [&_p]:m-0`}>
    <Markdown remarkPlugins={[remarkGfm]} components={mdComponents} urlTransform={chatUrlTransform}>
      {props.text}
    </Markdown>
  </div>
);

const TREND_ICON = { up: ArrowUpRight01Icon, down: ArrowDownRight01Icon, flat: ArrowRight02Icon } as const;

const Metric: R<"Metric"> = ({ props }) => {
  const trendIcon = props.trend ? TREND_ICON[props.trend] : null;
  return (
    <div className="flex min-w-0 flex-1 flex-col gap-1 rounded-lg bg-muted/25 px-4 py-3">
      <FadeText className="text-sm text-muted-foreground">{props.label}</FadeText>
      <FadeText className="text-xl font-semibold tabular-nums tracking-tight text-foreground">
        {String(props.value)}
      </FadeText>
      {(props.delta || trendIcon) && (
        <span className="flex items-center gap-1 text-sm text-muted-foreground">
          {trendIcon && <Icon icon={trendIcon} className="size-3.5 shrink-0" aria-hidden />}
          {props.delta}
        </span>
      )}
    </div>
  );
};

const Callout: R<"Callout"> = ({ props }) => {
  const tone = CALLOUT_ACCENT[props.tone ?? "info"];
  return (
    <div className={`space-y-1 border-l-2 py-0.5 pl-4 ${tone.border}`}>
      {props.title && <p className={`text-sm font-medium ${tone.title}`}>{props.title}</p>}
      <div className={`${MD_CLASS} text-base text-foreground/90 [&_p]:m-0`}>
        <Markdown remarkPlugins={[remarkGfm]} components={mdComponents}>
          {props.text}
        </Markdown>
      </div>
    </div>
  );
};

const List: R<"List"> = ({ props }) => {
  const items = props.items.map((item, i) => <li key={i}>{item}</li>);
  return props.ordered ? (
    <ol className="list-decimal space-y-2 pl-6 text-base">{items}</ol>
  ) : (
    <ul className="list-disc space-y-2 pl-6 text-base">{items}</ul>
  );
};

const Progress: R<"Progress"> = ({ props }) => {
  const max = props.max && props.max > 0 ? props.max : 100;
  const pct = Math.min(Math.max((props.value / max) * 100, 0), 100);
  return (
    <div className="flex flex-col gap-1">
      <div className="flex justify-between gap-2 text-base text-muted-foreground">
        <FadeText>{props.label}</FadeText>
        <span className="tabular-nums">{max === 100 ? `${Math.round(pct)}%` : `${props.value} / ${max}`}</span>
      </div>
      <div
        className="h-2 overflow-hidden rounded-full bg-muted"
        role="progressbar"
        aria-valuenow={props.value}
        aria-valuemax={max}
      >
        <div className="h-full rounded-full bg-primary" style={{ width: `${pct}%` }} />
      </div>
    </div>
  );
};

const Fact: R<"Fact"> = ({ props }) => (
  <div className="flex justify-between gap-4 border-b border-border/60 py-2 last:border-b-0">
    <dt className="text-sm text-muted-foreground">{props.label}</dt>
    <dd className="text-right text-base text-foreground">{String(props.value)}</dd>
  </div>
);

const Facts: R<"Facts"> = ({ props, renderNode }) => <dl className="flex flex-col">{renderNode(props.items)}</dl>;

const Tag: R<"Tag"> = ({ props }) => (
  <span className={`text-sm ${TAG_TEXT[props.tone ?? "neutral"]}`}>{props.text}</span>
);

const Tags: R<"Tags"> = ({ props, renderNode }) => (
  <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1 [&>*:not(:last-child)]:after:ml-2.5 [&>*:not(:last-child)]:after:text-muted-foreground/50 [&>*:not(:last-child)]:after:content-['·']">
    {renderNode(props.items)}
  </div>
);

const Table: R<"Table"> = ({ props }) => (
  <div data-scrollable className="max-w-full overflow-x-auto">
    <table className="w-full text-sm [overflow-wrap:break-word]">
      {props.caption && <caption className="pb-2 text-left text-sm text-muted-foreground">{props.caption}</caption>}
      <thead>
        <tr>
          {props.columns.map((c, i) => (
            <th
              key={i}
              className="border-b border-border px-3 py-2 text-left text-sm font-medium text-muted-foreground first:pl-0"
            >
              {c}
            </th>
          ))}
        </tr>
      </thead>
      <tbody>
        {props.rows.map((row, r) => (
          <tr key={r} className="border-b border-border/50 last:border-b-0">
            {props.columns.map((_, c) => {
              const v = row[c];
              return (
                <td
                  key={c}
                  className={`px-3 py-2 align-top text-base first:pl-0 ${typeof v === "number" ? "text-right tabular-nums" : ""}`}
                >
                  {v === null || v === undefined ? "" : typeof v === "boolean" ? (v ? "yes" : "no") : String(v)}
                </td>
              );
            })}
          </tr>
        ))}
      </tbody>
    </table>
  </div>
);

// Charts: series become columns s0, s1, … of one row per label, so a
// series name never has to be a valid CSS identifier.
interface SeriesNode {
  props: { name: string; values: number[] };
}

function seriesData(
  labels: string[],
  series: unknown,
): { rows: Record<string, unknown>[]; config: ChartConfig; keys: string[] } {
  const list = (Array.isArray(series) ? series : []) as SeriesNode[];
  const keys = list.map((_, i) => `s${i}`);
  const config: ChartConfig = {};
  list.forEach((s, i) => {
    config[`s${i}`] = { label: s.props?.name ?? `Series ${i + 1}`, color: seriesColor(i) };
  });
  const rows = labels.map((label, i) => {
    const row: Record<string, unknown> = { label };
    list.forEach((s, j) => {
      row[`s${j}`] = s.props?.values?.[i] ?? 0;
    });
    return row;
  });
  return { rows, config, keys };
}

const CHART_CLASS = "aspect-auto h-56 w-full text-base";

const BarChartView: R<"BarChart"> = ({ props }) => {
  const { rows, config, keys } = useMemo(() => seriesData(props.labels, props.series), [props.labels, props.series]);
  return (
    <ChartContainer
      config={config}
      className={props.horizontal ? "aspect-auto w-full text-base" : CHART_CLASS}
      style={props.horizontal ? { height: Math.max(160, rows.length * 32 + 48) } : undefined}
    >
      <BarChart
        data={rows}
        layout={props.horizontal ? "vertical" : "horizontal"}
        margin={{ left: 0, right: 8, top: 8 }}
      >
        <CartesianGrid vertical={!!props.horizontal} horizontal={!props.horizontal} />
        {props.horizontal ? (
          <>
            <XAxis type="number" tickLine={false} axisLine={false} />
            <YAxis type="category" dataKey="label" tickLine={false} axisLine={false} width={110} />
          </>
        ) : (
          <>
            <XAxis dataKey="label" tickLine={false} axisLine={false} />
            <YAxis tickLine={false} axisLine={false} width={40} />
          </>
        )}
        <ChartTooltip content={<ChartTooltipContent className="text-base" />} />
        {keys.length > 1 && <ChartLegend content={<ChartLegendContent />} />}
        {keys.map((k) => (
          <Bar key={k} dataKey={k} fill={`var(--color-${k})`} radius={3} stackId={props.stacked ? "a" : undefined} />
        ))}
      </BarChart>
    </ChartContainer>
  );
};

const LineChartView: R<"LineChart"> = ({ props }) => {
  const { rows, config, keys } = useMemo(() => seriesData(props.labels, props.series), [props.labels, props.series]);
  const common = (
    <>
      <CartesianGrid vertical={false} />
      <XAxis dataKey="label" tickLine={false} axisLine={false} />
      <YAxis tickLine={false} axisLine={false} width={40} />
      <ChartTooltip content={<ChartTooltipContent className="text-base" />} />
      {keys.length > 1 && <ChartLegend content={<ChartLegendContent />} />}
    </>
  );
  return (
    <ChartContainer config={config} className={CHART_CLASS}>
      {props.area ? (
        <AreaChart data={rows} margin={{ left: 0, right: 8, top: 8 }}>
          {common}
          {keys.map((k) => (
            <Area
              key={k}
              dataKey={k}
              type="monotone"
              stroke={`var(--color-${k})`}
              fill={`var(--color-${k})`}
              fillOpacity={0.2}
            />
          ))}
        </AreaChart>
      ) : (
        <LineChart data={rows} margin={{ left: 0, right: 8, top: 8 }}>
          {common}
          {keys.map((k) => (
            <Line key={k} dataKey={k} type="monotone" stroke={`var(--color-${k})`} strokeWidth={2} dot={false} />
          ))}
        </LineChart>
      )}
    </ChartContainer>
  );
};

const PieChartView: R<"PieChart"> = ({ props }) => {
  const { rows, config } = useMemo(() => {
    const config: ChartConfig = {};
    const rows = props.labels.map((label, i) => {
      config[`p${i}`] = { label, color: seriesColor(i) };
      return { key: `p${i}`, value: props.values[i] ?? 0 };
    });
    return { rows, config };
  }, [props.labels, props.values]);
  return (
    <ChartContainer config={config} className={CHART_CLASS}>
      <PieChart>
        <ChartTooltip content={<ChartTooltipContent nameKey="key" hideLabel className="text-base" />} />
        <Pie data={rows} dataKey="value" nameKey="key" innerRadius="45%" strokeWidth={2}>
          {rows.map((r) => (
            <Cell key={r.key} fill={`var(--color-${r.key})`} />
          ))}
        </Pie>
        <ChartLegend content={<ChartLegendContent nameKey="key" />} />
      </PieChart>
    </ChartContainer>
  );
};

// Interaction. Buttons fire the renderer's action; inside a Form the
// primary button validates the fields first. Soft tonal surfaces keep
// inline follow-up actions calm inside the transcript instead of stark
// solid-white fills.
const GENUI_BUTTON_TONE = {
  primary:
    "border border-foreground/[0.15] bg-foreground/[0.09] text-foreground hover:border-foreground/[0.22] hover:bg-foreground/[0.15]",
  secondary:
    "border border-foreground/[0.09] bg-transparent text-foreground/85 hover:border-foreground/[0.16] hover:bg-foreground/[0.06] hover:text-foreground",
  destructive:
    "border border-destructive/30 bg-destructive/10 text-destructive hover:border-destructive/45 hover:bg-destructive/15",
} as const;

/** The message a button sends to the agent, or null when it sends none
 *  (an @OpenUrl button). A button without an action sends its label. */
function sentMessage(label: string, action: unknown): string | null {
  if (action === undefined || action === null) return label;
  const steps = (action as { steps?: { type?: string; message?: unknown }[] }).steps;
  if (Array.isArray(steps)) {
    const step = steps.find((s) => s.type === "continue_conversation");
    return step && typeof step.message === "string" ? step.message : null;
  }
  const type = (action as { type?: string }).type;
  return type === undefined || type === "continue_conversation" ? label : null;
}

/** Inert controls: the block is streaming, already answered, or shown
 *  where nothing can be sent. */
function useInert(): boolean {
  const settled = useContext(GenuiInertContext);
  const streaming = useIsStreaming();
  return settled || streaming;
}

const GenButton: R<"Button"> = ({ props }) => {
  const triggerAction = useTriggerAction();
  const formName = useFormName();
  const inert = useInert();
  const streaming = useIsStreaming();
  const answer = useContext(GenuiAnswerContext);
  const validation = useFormValidation();
  const variant = props.variant ?? "primary";
  const message = sentMessage(props.label, props.action);
  const chosen = message !== null && answeredBy(answer, message);
  // An @OpenUrl-only button sends nothing, so it stays usable after the
  // block is answered.
  const disabled = message === null ? streaming : inert;
  return (
    <Button
      type="button"
      size="sm"
      variant="ghost"
      disabled={disabled}
      aria-pressed={chosen || undefined}
      className={`h-auto min-h-8 whitespace-normal rounded-lg px-3 py-1.5 text-left text-sm font-normal shadow-none transition-colors pointer-coarse:min-h-9 ${GENUI_BUTTON_TONE[variant]} ${chosen ? "border-foreground/30 bg-foreground/[0.14] text-foreground disabled:opacity-100" : ""}`}
      onClick={() => {
        if (validation && variant === "primary" && !validation.validateForm()) return;
        void triggerAction(props.label, formName, props.action as Parameters<typeof triggerAction>[2]);
      }}
    >
      {chosen && <Icon icon={Tick02Icon} className="size-3.5" aria-hidden />}
      {props.label}
    </Button>
  );
};

const Buttons: R<"Buttons"> = ({ props, renderNode }) => (
  <div className="flex flex-wrap gap-2.5">{renderNode(props.items)}</div>
);

const Form: R<"Form"> = ({ props, renderNode }) => {
  const validation = useCreateFormValidation();
  return (
    <FormValidationContext.Provider value={validation}>
      <FormNameContext.Provider value={props.name}>
        <div role="form" className="flex flex-col gap-4">
          {renderNode(props.fields)}
          {renderNode(props.buttons)}
        </div>
      </FormNameContext.Provider>
    </FormValidationContext.Provider>
  );
};

interface InputNode {
  type?: string;
  typeName?: string;
  props?: { name?: string; rules?: { required?: boolean } };
}

const Field: R<"Field"> = ({ props, renderNode }) => {
  const validation = useFormValidation();
  const input = props.input as unknown as InputNode;
  const name = input?.props?.name;
  const error = name ? validation?.errors[name] : undefined;
  const isCheckbox = input?.typeName === "Checkbox";
  return (
    <div className="flex flex-col gap-1.5">
      {!isCheckbox && (
        <label htmlFor={name} className="text-sm font-medium text-foreground">
          {props.label}
          {input?.props?.rules?.required && <span className="text-destructive"> *</span>}
        </label>
      )}
      {renderNode(props.input)}
      {error ? (
        <span className="text-sm text-destructive">{error}</span>
      ) : props.hint ? (
        <span className="text-sm text-muted-foreground">{props.hint}</span>
      ) : null}
    </div>
  );
};

/** Registers a field's rules with its form once the block settles, and
 *  returns the blur check. */
function useFieldRules(name: string, rules: unknown, value: unknown) {
  const streaming = useIsStreaming();
  const inert = useInert();
  const validation = useFormValidation();
  const parsed = useMemo(() => parseStructuredRules(rules), [rules]);
  useEffect(() => {
    if (streaming || parsed.length === 0 || !validation) return;
    validation.registerField(name, parsed, () => value);
    return () => validation.unregisterField(name);
  }, [name, parsed, streaming, validation, value]);
  return {
    inert,
    onFocus: () => validation?.clearFieldError(name),
    onBlur: (v: unknown) => {
      if (parsed.length > 0) validation?.validateField(name, v, parsed);
    },
  };
}

const GenInput: R<"Input"> = ({ props }) => {
  const field = useStateField<string>(props.name, props.value);
  const rules = useFieldRules(field.name, props.rules, field.value);
  return (
    <Input
      className="text-base"
      id={field.name}
      name={field.name}
      type={props.type ?? "text"}
      placeholder={props.placeholder ?? ""}
      value={(field.value as string | undefined) ?? ""}
      disabled={rules.inert}
      onFocus={rules.onFocus}
      onChange={(e) => field.setValue(e.target.value)}
      onBlur={(e) => rules.onBlur(e.target.value)}
    />
  );
};

const GenTextArea: R<"TextArea"> = ({ props }) => {
  const field = useStateField<string>(props.name, props.value);
  const rules = useFieldRules(field.name, props.rules, field.value);
  return (
    <Textarea
      id={field.name}
      name={field.name}
      rows={3}
      placeholder={props.placeholder ?? ""}
      value={(field.value as string | undefined) ?? ""}
      disabled={rules.inert}
      onFocus={rules.onFocus}
      onChange={(e) => field.setValue(e.target.value)}
      onBlur={(e) => rules.onBlur(e.target.value)}
    />
  );
};

const GenSelect: R<"Select"> = ({ props }) => {
  const field = useStateField<string>(props.name, props.value);
  const rules = useFieldRules(field.name, props.rules, field.value);
  const value = (field.value as string | undefined) ?? "";
  return (
    <Select
      value={value === "" ? undefined : value}
      disabled={rules.inert}
      onValueChange={(v) => {
        field.setValue(v);
        rules.onFocus();
      }}
    >
      <SelectTrigger id={field.name} className="text-base">
        <SelectValue placeholder={props.placeholder ?? "Choose…"} />
      </SelectTrigger>
      <SelectContent>
        {props.options
          .filter((o) => o !== "")
          .map((o) => (
            <SelectItem key={o} value={o} className="text-base">
              {o}
            </SelectItem>
          ))}
      </SelectContent>
    </Select>
  );
};

const GenCheckbox: R<"Checkbox"> = ({ props }) => {
  const field = useStateField<boolean>(props.name, props.value);
  const inert = useInert();
  return (
    <label className="flex cursor-pointer items-center gap-2 text-base">
      <input
        type="checkbox"
        className="size-4 accent-foreground"
        name={field.name}
        checked={field.value === true}
        disabled={inert}
        onChange={(e) => field.setValue(e.target.checked)}
      />
      <span>{props.label}</span>
    </label>
  );
};

// Series is data for its chart; on its own it renders nothing.
const Series: R<"Series"> = () => null;

/** A renderer of any component: the library holds them side by side. */
type AnyRenderer = ComponentRenderer<any>;

/** The Generated UI library the transcript renders `openui` blocks with. */
export const genuiReactLibrary = genuiLibrary<AnyRenderer>({
  Stack,
  Card,
  Grid,
  Tabs,
  Tab,
  Separator,
  Text,
  Metric,
  Callout,
  List,
  Progress,
  Facts,
  Fact,
  Tags,
  Tag,
  Table,
  Series,
  BarChart: BarChartView,
  LineChart: LineChartView,
  PieChart: PieChartView,
  Buttons,
  Button: GenButton,
  Form,
  Field,
  Input: GenInput,
  TextArea: GenTextArea,
  Select: GenSelect,
  Checkbox: GenCheckbox,
  Accordion: More.Accordion,
  AccordionItem: More.AccordionItem,
  Modal: More.Modal,
  Carousel: More.Carousel,
  Image: More.Image,
  ImageGallery: More.ImageGallery,
  CodeBlock: More.CodeBlock,
  Steps: More.Steps,
  Step: More.Step,
  EntityList: More.EntityList,
  Entity: More.Entity,
  FollowUps: More.FollowUps,
  ScatterChart: More.ScatterChartView,
  ScatterSeries: More.ScatterSeries,
  RadarChart: More.RadarChartView,
  RadialChart: More.RadialChartView,
  StackedBar: More.StackedBar,
  RadioGroup: More.RadioGroup,
  CheckBoxGroup: More.CheckBoxGroup,
  Switch: More.Switch,
  Slider: More.Slider,
  DatePicker: More.DatePicker,
  OptionCards: More.OptionCards,
  OptionCard: More.OptionCard,
  Chips: More.Chips,
  EditableTable: More.EditableTable,
} satisfies Record<GenuiComponentName, AnyRenderer>);
