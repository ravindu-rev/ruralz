// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { useState } from "react";
import { Button } from "./Button";

/** A button that puts a text on the clipboard and says whether that worked. */
export function CopyButton({ text, what }: { text: string; what: string }) {
  const [result, setResult] = useState("");
  const copy = async (): Promise<void> => {
    try {
      await navigator.clipboard.writeText(text);
      setResult("Copied");
    } catch {
      setResult("Not copied: select the text instead");
    }
  };
  return (
    <span className="copy">
      <Button
        look="quiet"
        label={`Copy ${what}`}
        onClick={() => {
          void copy();
        }}
      >
        Copy
      </Button>
      <span role="status">{result}</span>
    </span>
  );
}
