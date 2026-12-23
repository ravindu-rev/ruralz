// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

import { encodeQR, type Matrix } from "./qr";

/** The light modules a reader needs around the code. */
const margin = 4;

/** A text as a QR code, dark on light in either theme; nothing for a text too long for one. */
export function QRCode({ text, label }: { text: string; label: string }) {
  const matrix = encodeQR(text);
  if (matrix === undefined) {
    return null;
  }
  const side = matrix.size + 2 * margin;
  return (
    <svg className="qr" role="img" aria-label={label} viewBox={`0 0 ${side} ${side}`}>
      <rect width={side} height={side} fill="#fff" />
      <path d={pathOf(matrix)} fill="#000" shapeRendering="crispEdges" />
    </svg>
  );
}

/** Returns the path that covers the dark modules, one box for each run in a row. */
function pathOf(matrix: Matrix): string {
  const boxes: string[] = [];
  for (let y = 0; y < matrix.size; y++) {
    for (let x = 0; x < matrix.size; x++) {
      const start = x;
      while (x < matrix.size && matrix.dark(x, y)) {
        x++;
      }
      if (x > start) {
        boxes.push(`M${start + margin} ${y + margin}h${x - start}v1h${start - x}z`);
      }
    }
  }
  return boxes.join("");
}
