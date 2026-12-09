// Copies the original dashboard's React-free data layer (API client, stores,
// quota fetchers) into src/core. Rerun after bumping ORIGINAL_REF; never edit
// src/core by hand.
import fs from 'node:fs';
import path from 'node:path';
import { execSync } from 'node:child_process';

const original = path.resolve(process.argv[2] ?? '../original');
const src = path.join(original, 'src');
const out = path.resolve('src/core');
const entries = [
  'services/api/index.ts',
  'stores/index.ts',
  'utils/quota/index.ts',
  'utils/format.ts',
  'features/quota/quotaTimelineModel.ts',
  'features/quota/logic.ts',
  ...fs.readdirSync(path.join(src, 'features/quota/providers'), { withFileTypes: true })
    .filter((d) => d.isDirectory())
    .map((d) => `features/quota/providers/${d.name}/data.ts`),
];
const exts = ['.ts', '.tsx', '/index.ts', ''];
const resolve = (from, spec) => {
  const base = spec.startsWith('@/') ? path.join(src, spec.slice(2))
    : spec.startsWith('.') ? path.resolve(path.dirname(from), spec) : null;
  if (!base) return null;
  for (const e of exts) {
    const p = base + e;
    if (fs.existsSync(p) && fs.statSync(p).isFile()) return p;
  }
  throw new Error(`unresolved ${spec} from ${from}`);
};
const seen = new Set();
const visit = (file) => {
  if (seen.has(file)) return;
  seen.add(file);
  if (!/\.tsx?$/.test(file)) return;
  const text = fs.readFileSync(file, 'utf8');
  if (/^import (?!type)[^'"]*from ['"]react['"]/m.test(text) || /\.s?css['"]/.test(text)) throw new Error(`UI import in ${file}`);
  for (const m of text.matchAll(/(?:import|export)\s[^'"]*?['"]([^'"]+)['"]/g)) {
    const r = resolve(file, m[1]);
    if (r) visit(r);
  }
};
entries.forEach((e) => visit(path.join(src, e)));
fs.rmSync(out, { recursive: true, force: true });
for (const file of seen) {
  const dest = path.join(out, path.relative(src, file));
  fs.mkdirSync(path.dirname(dest), { recursive: true });
  fs.copyFileSync(file, dest);
}
const icons = ['antigravity', 'claude', 'codex', 'copilot', 'devin', 'devin-dark', 'gemini', 'grok', 'grok-dark', 'kimi-dark', 'kimi-light', 'kimi-tile-black', 'kimi-tile-white', 'meta', 'openai-dark', 'openai-light', 'qwen', 'vertex', 'iflow', 'glm', 'deepseek', 'minimax'];
fs.mkdirSync(path.join(out, 'assets/icons'), { recursive: true });
for (const name of icons) fs.copyFileSync(path.join(src, `assets/icons/${name}.svg`), path.join(out, `assets/icons/${name}.svg`));
const ref = execSync('git rev-parse --short HEAD', { cwd: original, encoding: 'utf8' }).trim();
fs.writeFileSync(path.join(out, 'ORIGINAL_REF'), `router-for-me/Cli-Proxy-API-Management-Center@${ref}\n`);
console.log(`vendored ${seen.size} files from ${ref}`);
