export type DiffLine = {
  kind: 'same' | 'add' | 'del';
  text: string;
  /** 1-based line numbers in the old / new text. */
  oldNo?: number;
  newNo?: number;
};

export type DiffHunk = { lines: DiffLine[] };

export type LineDiff = { hunks: DiffHunk[]; added: number; removed: number };

/** Beyond this many DP cells the middle block is shown as a plain replace. */
const MAX_CELLS = 6_000_000;
const CONTEXT = 3;

function diffLines(a: string[], b: string[]): DiffLine[] {
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length;
  let endB = b.length;
  while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) {
    endA--;
    endB--;
  }
  const out: DiffLine[] = [];
  for (let i = 0; i < start; i++) out.push({ kind: 'same', text: a[i], oldNo: i + 1, newNo: i + 1 });

  const n = endA - start;
  const m = endB - start;
  const middle: DiffLine['kind'][] = [];
  if (n * m <= MAX_CELLS) {
    // lcs[i][j] = LCS length of a[start+i..endA) and b[start+j..endB).
    const width = m + 1;
    const lcs = new Uint32Array((n + 1) * width);
    for (let i = n - 1; i >= 0; i--) {
      for (let j = m - 1; j >= 0; j--) {
        lcs[i * width + j] =
          a[start + i] === b[start + j]
            ? lcs[(i + 1) * width + j + 1] + 1
            : Math.max(lcs[(i + 1) * width + j], lcs[i * width + j + 1]);
      }
    }
    let i = 0;
    let j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && a[start + i] === b[start + j]) {
        middle.push('same');
        i++;
        j++;
      } else if (i < n && (j === m || lcs[(i + 1) * width + j] >= lcs[i * width + j + 1])) {
        middle.push('del');
        i++;
      } else {
        middle.push('add');
        j++;
      }
    }
  } else {
    for (let i = 0; i < n; i++) middle.push('del');
    for (let j = 0; j < m; j++) middle.push('add');
  }

  let i = start;
  let j = start;
  for (const kind of middle) {
    if (kind === 'same') out.push({ kind, text: a[i], oldNo: ++i, newNo: ++j });
    else if (kind === 'del') out.push({ kind, text: a[i], oldNo: ++i });
    else out.push({ kind, text: b[j], newNo: ++j });
  }
  for (let k = endA; k < a.length; k++) {
    out.push({ kind: 'same', text: a[k], oldNo: k + 1, newNo: k + 1 + (endB - endA) });
  }
  return out;
}

/** Line diff of two texts, grouped into hunks with a few lines of context. */
export function lineDiff(before: string, after: string): LineDiff {
  const lines = diffLines(before.split('\n'), after.split('\n'));
  const hunks: DiffHunk[] = [];
  let added = 0;
  let removed = 0;
  let current: DiffHunk | null = null;
  let lastChange = -Infinity;
  lines.forEach((line, index) => {
    if (line.kind === 'same') return;
    if (line.kind === 'add') added++;
    else removed++;
    const from = Math.max(0, index - CONTEXT);
    if (current && from <= lastChange + CONTEXT + 1) {
      current.lines.push(...lines.slice(lastChange + 1, index + 1));
    } else {
      if (current) current.lines.push(...lines.slice(lastChange + 1, lastChange + 1 + CONTEXT));
      current = { lines: lines.slice(from, index + 1) };
      hunks.push(current);
    }
    lastChange = index;
  });
  if (current) (current as DiffHunk).lines.push(...lines.slice(lastChange + 1, lastChange + 1 + CONTEXT));
  return { hunks, added, removed };
}
