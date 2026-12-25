// Markup contracts for the extracted approval card and attachment chips.
import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { QuestionCard } from "./question-card";
import { ApprovalCard } from "./approval-card";
import { AttachmentFileChip, AttachmentImageThumb } from "./attachments";
import type { ApprovalBlock, RenderBlock } from "../../lib/thread-reducer";
import type { MessageAttachmentMeta } from "../../lib/thread-events";

const approval = (over: Partial<ApprovalBlock>): ApprovalBlock => ({
  callId: "call-1",
  name: "execute",
  args: '{"command":"rm -rf build"}',
  status: "pending",
  ...over,
});

describe("ApprovalCard", () => {
  it("offers Approve and Deny while pending, with plain-English explanation and collapsible Details", () => {
    const html = renderToStaticMarkup(
      <ApprovalCard a={approval({ summary: "Removes the build output directory." })} chatId="c1" />,
    );
    expect(html).toContain("Execute");
    expect(html).toContain("Removes the build output directory.");
    expect(html).toContain("Details");
    expect(html).toContain("Approve");
    expect(html).toContain("Deny");
  });

  it("settles to the resolved status without buttons", () => {
    const html = renderToStaticMarkup(<ApprovalCard a={approval({ status: "approved" })} chatId="c1" />);
    expect(html).toContain("Approved");
    expect(html).not.toContain(">Approve<");
  });

  it("explains an expired gate", () => {
    const html = renderToStaticMarkup(<ApprovalCard a={approval({ status: "expired" })} chatId="c1" />);
    expect(html).toContain("Expired");
    expect(html).not.toContain(">Approve<");
  });
});

it("renders free text, one choice, and multiple choices on an Agent question card", () => {
  const question: NonNullable<RenderBlock["question"]> = {
    type: "question_request",
    request_id: "request-1",
    asked_by: "researcher",
    questions: [
      { question: "Title?", choices: [], multiple: false },
      { question: "Format?", choices: ["Brief", "Detailed"], multiple: false },
      { question: "Topics?", choices: ["Security", "Reliability"], multiple: true },
    ],
  };
  const pending = renderToStaticMarkup(
    <QuestionCard question={question} chatId="chat-1" onDismiss={async () => undefined} />,
  );
  expect(pending).toContain("Questions for you");
  expect(pending).toContain(">Dismiss<");
  expect(pending).not.toContain("<details");
  expect(pending).toContain("<textarea");
  expect(pending).toContain('type="radio"');
  expect(pending).toContain('type="checkbox"');
  const settled = renderToStaticMarkup(
    <QuestionCard
      question={{
        ...question,
        answers: [["Release"], [], ["Security", "Reliability"]],
      }}
      chatId="chat-1"
    />,
  );
  expect(settled).toContain("Answered");
  expect(settled).toContain("Release");
  expect(settled).toContain("Skipped");
  expect(settled).not.toContain("Send answers");
});

const att = (over: Partial<MessageAttachmentMeta>): MessageAttachmentMeta => ({
  id: "att-1",
  filename: "notes.pdf",
  content_type: "application/pdf",
  size_bytes: 2048,
  modality: "document",
  ...over,
});

describe("AttachmentFileChip", () => {
  it("opens the file in the preview pane from a transcript bubble", () => {
    const html = renderToStaticMarkup(<AttachmentFileChip att={att({})} />);
    expect(html).toContain("notes.pdf");
    expect(html).toContain("2.0 KB");
    expect(html).toContain('title="Open notes.pdf"');
  });

  it("renders a removable chip in the composer", () => {
    const html = renderToStaticMarkup(<AttachmentFileChip att={att({})} onRemove={() => {}} />);
    expect(html).toContain('title="Remove"');
    expect(html).not.toContain('title="Open notes.pdf"');
  });
});

describe("AttachmentImageThumb", () => {
  it("renders the filename and the fallback icon before the preview loads", () => {
    const html = renderToStaticMarkup(
      <AttachmentImageThumb
        att={att({ filename: "shot.png", content_type: "image/png", modality: "image", id: "pending-1" })}
      />,
    );
    expect(html).toContain('title="shot.png"');
  });
});
