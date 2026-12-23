// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QuestionCard } from "./question-card";
import * as approvalsApi from "../../lib/api/approvals";
import type { RenderBlock } from "../../lib/thread-reducer";

describe("QuestionCard Other option", () => {
  const postSpy = vi.spyOn(approvalsApi, "postQuestionAnswer");

  beforeEach(() => {
    postSpy.mockReset();
    postSpy.mockResolvedValue(undefined);
  });

  afterEach(() => {
    cleanup();
  });

  it("lets a single-choice question submit a custom Other comment and switch back to a preset", () => {
    const question: NonNullable<RenderBlock["question"]> = {
      type: "question_request",
      request_id: "req-single",
      questions: [{ question: "Which dataset?", choices: ["Option A", "Option B"], multiple: false }],
    };
    render(<QuestionCard question={question} chatId="chat-1" />);

    const sendButton = screen.getByRole("button", { name: "Send answer" }) as HTMLButtonElement;
    expect(sendButton.disabled).toBe(true);

    // Selecting Other reveals the comment field but keeps submit disabled until non-blank.
    fireEvent.click(screen.getByLabelText("Other"));
    const comment = screen.getByLabelText("Which dataset? — Other");
    expect(sendButton.disabled).toBe(true);

    fireEvent.change(comment, { target: { value: "   " } });
    expect(sendButton.disabled).toBe(true);

    fireEvent.change(comment, { target: { value: "  Use clinic C instead  " } });
    expect(sendButton.disabled).toBe(false);

    // Switching back to a preset hides the Other field and submits the preset choice.
    fireEvent.click(screen.getByLabelText("Option A"));
    expect(screen.queryByLabelText("Which dataset? — Other")).toBeNull();

    // Switching back to Other preserves the typed comment and submits the trimmed text.
    fireEvent.click(screen.getByLabelText("Other"));
    expect((screen.getByLabelText("Which dataset? — Other") as HTMLTextAreaElement).value).toBe(
      "  Use clinic C instead  ",
    );
    fireEvent.click(sendButton);

    expect(postSpy).toHaveBeenCalledTimes(1);
    expect(postSpy).toHaveBeenCalledWith("chat-1", "req-single", [["Use clinic C instead"]]);
  });

  it("lets a multi-choice question combine preset choices with an Other comment", () => {
    const question: NonNullable<RenderBlock["question"]> = {
      type: "question_request",
      request_id: "req-multi",
      questions: [{ question: "Topics?", choices: ["Security", "Reliability"], multiple: true }],
    };
    render(<QuestionCard question={question} chatId="chat-2" />);

    fireEvent.click(screen.getByLabelText("Security"));
    fireEvent.click(screen.getByLabelText("Other"));
    fireEvent.change(screen.getByLabelText("Topics? — Other"), { target: { value: "Also check latency" } });
    fireEvent.click(screen.getByRole("button", { name: "Send answer" }));

    expect(postSpy).toHaveBeenCalledTimes(1);
    expect(postSpy).toHaveBeenCalledWith("chat-2", "req-multi", [["Security", "Also check latency"]]);
  });

  it("submits only selected presets when Other is unchecked in multi-choice mode", () => {
    const question: NonNullable<RenderBlock["question"]> = {
      type: "question_request",
      request_id: "req-multi-uncheck",
      questions: [{ question: "Topics?", choices: ["Security", "Reliability"], multiple: true }],
    };
    render(<QuestionCard question={question} chatId="chat-3" />);

    fireEvent.click(screen.getByLabelText("Reliability"));
    const otherCheckbox = screen.getByLabelText("Other");
    fireEvent.click(otherCheckbox);
    fireEvent.change(screen.getByLabelText("Topics? — Other"), { target: { value: "Temporary note" } });
    fireEvent.click(otherCheckbox);
    expect(screen.queryByLabelText("Topics? — Other")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Send answer" }));
    expect(postSpy).toHaveBeenCalledWith("chat-3", "req-multi-uncheck", [["Reliability"]]);
  });
});
