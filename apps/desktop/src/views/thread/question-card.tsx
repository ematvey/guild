import { useId, useState } from "react";
import { MessageCircleQuestion } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { postQuestionAnswer } from "../../lib/api/approvals";
import type { RenderBlock } from "../../lib/thread-reducer";
import { Frame } from "../frame";

export function QuestionCard({
  question, chatId,
}: {
  question: NonNullable<RenderBlock["question"]>;
  chatId: string | null;
}) {
  const id = useId();
  const [answers, setAnswers] = useState<string[][]>(() => question.questions.map(() => []));
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string>();
  const settled = question.answers;
  const canAnswer = chatId !== null && !settled;
  const complete = answers.every((answer) => answer.some((value) => value.trim() !== ""));
  function setAnswer(index: number, value: string[]) {
    setAnswers((current) => current.map((previous, i) => i === index ? value : previous));
  }

  return (
    <Frame
      title={question.asked_by ? `Questions from ${question.asked_by}` : "Agent questions"}
      icon={<MessageCircleQuestion className="size-3 shrink-0 text-muted-foreground" />}
      defaultOpen
      badge={settled ? <span className="text-muted-foreground">Answered</span> : undefined}
    >
      <form className="space-y-4" onSubmit={(event) => {
        event.preventDefault();
        if (!chatId || !canAnswer || sending || !complete) return;
        setSending(true);
        setError(undefined);
        void postQuestionAnswer(chatId, question.request_id, answers).catch((cause: unknown) => {
          setError(cause instanceof Error ? cause.message : "Could not send your answers");
          setSending(false);
        });
      }}>
        {question.questions.map(({ question: prompt, choices, multiple }, index) => (
          <fieldset className="min-w-0 space-y-1.5" key={index} disabled={sending || !canAnswer}>
            <legend className="text-sm font-medium">{prompt}</legend>
            {settled ? (
              <ul className="space-y-1 text-sm text-muted-foreground">
                {settled[index]?.map((answer, i) => <li className="whitespace-pre-wrap break-words" key={i}>{answer}</li>)}
              </ul>
            ) : choices.length === 0 ? (
              <textarea
                aria-label={prompt}
                className="min-h-20 w-full rounded-md border bg-background px-3 py-2 text-base"
                value={answers[index]?.[0] ?? ""}
                onChange={(event) => setAnswer(index, [event.currentTarget.value])}
              />
            ) : (
              <div className="space-y-1">
                {choices.map((choice, i) => (
                  <label key={i} className="flex min-h-9 items-start gap-2 rounded-md border px-3 py-2 text-sm">
                    <input
                      className="mt-0.5 shrink-0"
                      name={`${id}-${index}`}
                      type={multiple ? "checkbox" : "radio"}
                      checked={answers[index]?.includes(choice) ?? false}
                      onChange={(event) => {
                        const current = answers[index] ?? [];
                        setAnswer(index, multiple
                          ? event.currentTarget.checked ? [...current, choice] : current.filter((value) => value !== choice)
                          : [choice]);
                      }}
                    />
                    <span className="min-w-0 break-words">{choice}</span>
                  </label>
                ))}
              </div>
            )}
          </fieldset>
        ))}
        {canAnswer && <Button size="sm" type="submit" disabled={!complete || sending}>{sending ? "Sending…" : "Send answers"}</Button>}
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      </form>
    </Frame>
  );
}
