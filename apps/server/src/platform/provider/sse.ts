// Server-Sent Events data framing for the kagent A2A stream.

export interface SseDecoder {
  /** Pushes bytes; yields complete data payloads in order. */
  push(chunk: Uint8Array): string[];
  /** Ends the stream; yields any final pending payload. Throws nothing. */
  end(): string[];
}

export function createSseDecoder(): SseDecoder {
  const decoder = new TextDecoder();
  let buffer = "";
  let dataLines: string[] = [];
  const frames: string[] = [];

  const flush = (): void => {
    if (dataLines.length > 0) {
      frames.push(dataLines.join("\n"));
      dataLines = [];
    }
  };

  const consumeLine = (line: string): void => {
    if (line === "") {
      flush();
      return;
    }
    if (line.startsWith(":")) return; // comment / keep-alive
    if (line.startsWith("data:")) {
      dataLines.push(line.slice(5).replace(/^ /, ""));
    }
    // event:, id:, retry: and unknown fields carry no payload the
    // adapters read.
  };

  return {
    push(chunk: Uint8Array): string[] {
      buffer += decoder.decode(chunk, { stream: true });
      for (;;) {
        const nl = buffer.indexOf("\n");
        if (nl === -1) break;
        const line = buffer.slice(0, nl).replace(/\r$/, "");
        buffer = buffer.slice(nl + 1);
        consumeLine(line);
      }
      const out = frames.splice(0, frames.length);
      return out;
    },
    end(): string[] {
      buffer += decoder.decode();
      if (buffer !== "") {
        consumeLine(buffer.replace(/\r$/, ""));
        buffer = "";
      }
      flush();
      return frames.splice(0, frames.length);
    },
  };
}
