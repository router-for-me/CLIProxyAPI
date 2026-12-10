import type { DiffLine } from './diff';

/** Keys whose values are credentials, matched against the key or any list parent. */
const SECRET_KEY = /(api-?keys?|secret|token|password|passwd|credential|authorization|cookie)/i;
const KEY_LINE = /^(\s*)(-\s+)?("?[\w.-]+"?)\s*:\s*(.*)$/;
const ITEM_LINE = /^(\s*)-\s+(.+)$/;
/** A commented-out `key: value`, e.g. `#   api-keys: ["sk-…"]`. */
const COMMENTED_KEY = /^\s*#+\s*(?:-\s+)?("?[\w.-]+"?)\s*:\s*(\S.*)$/;
/** Key-shaped tokens are hidden wherever they appear, comments included. */
const TOKEN = /\b(?:sk|pk|rk|ghp|gho|github_pat|xox[abp])[-_][A-Za-z0-9_-]{16,}/;
/** The password in a URL's userinfo, e.g. `socks5://user:pass@host`. */
const URL_PASSWORD = /:\/\/[^\s/@:]*:([^\s/@]+)@/;

/**
 * Line-based scan of YAML for credential values. Returns, per 0-based line index,
 * the column where the secret value starts (it runs to the end of the line).
 */
export function findSecrets(lines: readonly string[]): Map<number, number> {
  const found = new Map<number, number>();
  // Indent of the nearest enclosing secret key whose value is a nested list.
  let secretParent = -1;
  lines.forEach((text, index) => {
    const trimmed = text.trimStart();
    if (!trimmed) return;
    const token = TOKEN.exec(text);
    if (token) found.set(index, token.index);
    const password = URL_PASSWORD.exec(text);
    if (password) {
      const column = password.index + password[0].length - password[1].length - 1;
      found.set(index, Math.min(column, found.get(index) ?? column));
    }
    if (trimmed.startsWith('#')) {
      const commented = COMMENTED_KEY.exec(text);
      if (commented && SECRET_KEY.test(commented[1])) {
        const column = text.length - commented[2].length;
        found.set(index, Math.min(column, found.get(index) ?? column));
      }
      return;
    }
    const indent = text.length - trimmed.length;
    if (secretParent >= 0 && indent <= secretParent && !trimmed.startsWith('-')) secretParent = -1;
    const key = KEY_LINE.exec(text);
    if (key) {
      const [, , dash = '', name, value] = key;
      if (!SECRET_KEY.test(name)) return;
      // A comment-only value is empty: the secret sits in the nested list below.
      if (!value || value.startsWith('#')) secretParent = indent + dash.length;
      else found.set(index, Math.min(text.length - value.length, found.get(index) ?? Infinity));
      return;
    }
    const item = ITEM_LINE.exec(text);
    if (item && secretParent >= 0 && indent >= secretParent) {
      found.set(index, Math.min(text.length - item[2].length, found.get(index) ?? Infinity));
    }
  });
  return found;
}

/** Masks a diff line when either side marks it secret; unchanged lines can be secret only in the old text. */
export function diffMasker(before: string, after: string): (line: DiffLine) => string {
  const old = findSecrets(before.split('\n'));
  const next = findSecrets(after.split('\n'));
  return (line) => {
    const columns = [
      line.oldNo === undefined ? undefined : old.get(line.oldNo - 1),
      line.newNo === undefined ? undefined : next.get(line.newNo - 1),
    ].filter((column) => column !== undefined);
    return columns.length ? `${line.text.slice(0, Math.min(...columns))}••••••••` : line.text;
  };
}
