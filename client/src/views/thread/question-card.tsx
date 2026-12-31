import { useId, useState } from "react";
import { Comment01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { postQuestionAnswer } from "../../lib/api/approvals";
import type { RenderBlock } from "../../lib/thread-reducer";

export function QuestionCard({
  question,
  chatId,
  stopping = false,
  onDismiss,
}: {
  question: NonNullable<RenderBlock["question"]>;
  chatId: string | null;
  stopping?: boolean;
  onDismiss?: () => Promise<string | undefined>;
}) {
  const id = useId();
  const [answers, setAnswers] = useState<string[][]>(() => question.questions.map(() => []));
  const [otherSelected, setOtherSelected] = useState<boolean[]>(() => question.questions.map(() => false));
  const [otherTexts, setOtherTexts] = useState<string[]>(() => question.questions.map(() => ""));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string>();
  const settled = question.answers;
  const canAnswer = chatId !== null && !settled;
  const selections = question.questions.map((_, index) => {
    const base = (answers[index] ?? []).filter((value) => value.trim() !== "");
    const custom = otherSelected[index] ? (otherTexts[index] ?? "").trim() : "";
    return custom !== "" ? [...base, custom] : base;
  });
  const hasAnswer = selections.some((answer) => answer.length > 0);
  function setAnswer(index: number, value: string[]) {
    setAnswers((current) => current.map((previous, i) => (i === index ? value : previous)));
  }
  function setOtherChecked(index: number, checked: boolean) {
    setOtherSelected((current) => current.map((previous, i) => (i === index ? checked : previous)));
  }
  function setOtherText(index: number, value: string) {
    setOtherTexts((current) => current.map((previous, i) => (i === index ? value : previous)));
  }

  if (!canAnswer) {
    return (
      <div className="space-y-2 rounded-2xl bg-secondary/50 px-4 py-3 text-base">
        <p className="font-medium">{settled ? "Answered" : "Unanswered"}</p>
        {question.questions.map(({ question: prompt }, index) => (
          <div key={index}>
            <p>{prompt}</p>
            {settled?.[index]?.length === 0 && <p className="text-muted-foreground">Skipped</p>}
            {settled?.[index]?.map((answer, i) => (
              <p className="whitespace-pre-wrap break-words text-muted-foreground" key={i}>
                {answer}
              </p>
            ))}
          </div>
        ))}
      </div>
    );
  }

  return (
    <section aria-labelledby={id} className="overflow-hidden rounded-3xl">
      <header className="flex items-center gap-3 px-4 pb-3 pt-4 sm:px-5">
        <Icon icon={Comment01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        <h2 id={id} className="text-sm font-semibold">
          Questions for you
        </h2>
      </header>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          if (!chatId || !canAnswer || sending || stopping || !hasAnswer) return;
          setSending(true);
          setError(undefined);
          void postQuestionAnswer(chatId, question.request_id, selections).catch((cause: unknown) => {
            setError(cause instanceof Error ? cause.message : "Could not send your answers");
            setSending(false);
          });
        }}
      >
        <div data-scrollable className="max-h-[40dvh] space-y-4 overflow-y-auto overscroll-none px-4 pb-3 sm:px-5">
          {question.questions.map(({ question: prompt, choices, multiple }, index) => {
            const safeChoices = Array.isArray(choices) ? choices : [];
            const isOther = otherSelected[index] ?? false;
            return (
              <fieldset className="min-w-0" key={index} disabled={sending || stopping}>
                <legend className="mb-3 block text-base font-medium">{prompt}</legend>
                {safeChoices.length === 0 ? (
                  <textarea
                    aria-label={prompt}
                    className="min-h-20 w-full rounded-xl border border-border bg-background/65 px-3 py-2 text-base outline-none"
                    value={answers[index]?.[0] ?? ""}
                    onChange={(event) => setAnswer(index, [event.currentTarget.value])}
                  />
                ) : (
                  <div className="space-y-2">
                    {safeChoices.map((choice, i) => (
                      <label
                        key={i}
                        className="flex min-h-9 cursor-pointer items-start gap-2 rounded-xl bg-background/65 px-3 py-2 text-sm transition-colors hover:bg-background has-[:checked]:bg-primary/10 has-[:checked]:ring-1 has-[:checked]:ring-primary/35"
                      >
                        <input
                          className="mt-0.5 shrink-0"
                          name={`${id}-${index}`}
                          type={multiple ? "checkbox" : "radio"}
                          checked={answers[index]?.includes(choice) ?? false}
                          onChange={(event) => {
                            const current = answers[index] ?? [];
                            if (!multiple) setOtherChecked(index, false);
                            setAnswer(
                              index,
                              multiple
                                ? event.currentTarget.checked
                                  ? [...current, choice]
                                  : current.filter((value) => value !== choice)
                                : [choice],
                            );
                          }}
                        />
                        <span className="min-w-0 break-words">{choice}</span>
                      </label>
                    ))}
                    <div
                      className={`rounded-xl text-sm transition-colors ${
                        isOther ? "bg-primary/10 ring-1 ring-primary/35" : "bg-background/65 hover:bg-background"
                      }`}
                    >
                      <label className="flex min-h-9 cursor-pointer items-start gap-2 px-3 py-2">
                        <input
                          className="mt-0.5 shrink-0"
                          name={`${id}-${index}`}
                          type={multiple ? "checkbox" : "radio"}
                          checked={isOther}
                          onChange={(event) => {
                            const checked = event.currentTarget.checked;
                            setOtherChecked(index, checked);
                            if (!multiple && checked) {
                              setAnswer(index, []);
                            }
                          }}
                        />
                        <span className="min-w-0 break-words">Other</span>
                      </label>
                      {isOther && (
                        <div className="px-3 pb-2.5">
                          <textarea
                            autoFocus
                            rows={2}
                            aria-label={`${prompt} — Other`}
                            placeholder="Write your answer or comment…"
                            className="min-h-14 w-full resize-y rounded-lg border border-border bg-background/80 px-2.5 py-1.5 text-sm outline-none"
                            value={otherTexts[index] ?? ""}
                            onChange={(event) => setOtherText(index, event.currentTarget.value)}
                            onKeyDown={(event) => {
                              if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) {
                                event.preventDefault();
                                event.currentTarget.form?.requestSubmit();
                              }
                            }}
                          />
                        </div>
                      )}
                    </div>
                  </div>
                )}
              </fieldset>
            );
          })}
          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}
        </div>
        <footer className="flex flex-wrap items-center justify-end gap-2 border-t border-border/60 px-4 py-3 sm:px-5">
          {onDismiss && (
            <Button
              size="sm"
              variant="ghost"
              type="button"
              disabled={sending || stopping}
              onClick={() => {
                setError(undefined);
                void onDismiss().then(setError);
              }}
            >
              {stopping ? "Stopping…" : "Dismiss"}
            </Button>
          )}
          <Button size="sm" type="submit" disabled={!hasAnswer || sending || stopping}>
            {sending ? "Sending…" : question.questions.length === 1 ? "Send answer" : "Send answers"}
          </Button>
        </footer>
      </form>
    </section>
  );
}
