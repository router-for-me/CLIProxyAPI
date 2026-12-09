// Screenshots prox-ui with simulated accounts. No backend is contacted.
// Usage (from prox-ui, after `bun run build`): bun scripts/screenshots.ts <outdir>
// First time: `bunx playwright install chromium`.
import { chromium } from 'playwright';
import fs from 'node:fs';

const out = process.argv[2] ?? 'shots';
fs.mkdirSync(out, { recursive: true });
const html = fs.readFileSync(process.env.HTML ?? 'dist/index.html', 'utf8');
const H = 3600, now = Math.floor(Date.now() / 1000);

// Deterministic pseudo-random so the shots are reproducible.
let seed = 7;
const rnd = () => ((seed = (seed * 16807) % 2147483647) / 2147483647);

interface Fake { provider: 'claude' | 'codex'; email: string; remaining: number; resetIn: number; burn: number }
const people = ['ada', 'linus', 'grace', 'ken', 'barbara', 'dennis', 'margaret', 'alan', 'radia', 'guido'];
const fakes: Fake[] = [
  ...[78, 52, 91, 64, 35, 83].map((r, i) => ({ provider: 'claude' as const, email: `${people[i]}@example.com`, remaining: r, resetIn: (10 + i * 22) * H, burn: 1.4 + rnd() * 1.6 })),
  ...[88, 41, 12, 70].map((r, i) => ({ provider: 'codex' as const, email: `${people[6 + i]}@example.dev`, remaining: r, resetIn: (6 + i * 31) * H, burn: 1 + rnd() * 2.2 })),
];

const files = fakes.map((f, i) => {
  const name = `${f.provider}-${f.email}.json`;
  return {
    id: name, name, label: f.email, email: f.email, provider: f.provider, type: f.provider,
    account_type: 'oauth', auth_index: `demo${String(i).padStart(12, '0')}`, source: 'file',
    status: 'active', status_message: '', disabled: false, unavailable: false, cooldowns: [], recent_requests: [],
    ...(f.provider === 'codex' ? { id_token: { chatgpt_account_id: `acct-demo-${i}`, plan_type: 'pro' } } : {}),
  };
});
const byIndex = new Map(files.map((f, i) => [f.auth_index, fakes[i]]));

const iso = (s: number) => new Date(s * 1000).toISOString();
const claudeUsage = (f: Fake) => ({
  five_hour: { utilization: Math.round(rnd() * 40), resets_at: iso(now + 3 * H) },
  seven_day: { utilization: 100 - f.remaining, resets_at: iso(now + f.resetIn) },
  extra_usage: { is_enabled: false, monthly_limit: null, used_credits: null, utilization: null },
});
const codexUsage = (f: Fake) => ({
  plan_type: 'pro',
  rate_limit: {
    allowed: true, limit_reached: false,
    primary_window: { used_percent: Math.round(rnd() * 30), limit_window_seconds: 5 * H, reset_after_seconds: 2 * H, reset_at: now + 2 * H },
    secondary_window: { used_percent: 100 - f.remaining, limit_window_seconds: 7 * 24 * H, reset_after_seconds: f.resetIn, reset_at: now + f.resetIn },
  },
  credits: { has_credits: false, unlimited: false, balance: '0' },
  rate_limit_reset_credits: { available_count: 0, applicable_available_count: 0 },
});
const wrap = (status: number, body: unknown) => JSON.stringify({ status_code: status, header: {}, body: JSON.stringify(body) });

// Three days of history, walked backwards from now: usage follows the time of day,
// and crossing the previous weekly reset drops the account to where it was before its refill.
const history: Record<string, { t: number; r: number }[]> = {};
files.forEach((file, i) => {
  const f = fakes[i];
  const lastReset = now + f.resetIn - 7 * 24 * H;
  const samples: { t: number; r: number }[] = [];
  let r = f.remaining;
  for (let t = now - 1800; t > now - 4 * 24 * H; t -= 1800) {
    const hour = new Date(t * 1000).getUTCHours();
    const busy = hour >= 8 && hour <= 23 ? 1.5 : 0.15;
    if (t < lastReset && t + 1800 >= lastReset) r = 6 + rnd() * 14;
    r = Math.min(100, r + f.burn * busy * 0.16 * (0.6 + rnd() * 0.8));
    samples.unshift({ t: t * 1000, r: Math.round(r * 10) / 10 });
  }
  history[file.name] = samples;
});

const browser = await chromium.launch({ args: ['--no-sandbox'] });
const shoot = async (route: string, file: string, theme: string, opts: { full?: boolean; click?: string; width?: number; height?: number } = {}) => {
  const ctx = await browser.newContext({ viewport: { width: opts.width ?? 1600, height: opts.height ?? 1078 }, deviceScaleFactor: 1.25 });
  await ctx.addInitScript(([t, h]) => { localStorage.setItem('prox-theme', t); localStorage.setItem('prox-quota-history-v1', h); }, [theme, JSON.stringify(history)]);
  const page = await ctx.newPage();
  page.on('pageerror', (e) => console.log('pageerror', e.message));
  await page.route('**/*', async (r) => {
    const req = r.request(), url = new URL(req.url());
    if (url.pathname === '/demo.html') return r.fulfill({ body: html, contentType: 'text/html' });
    const p = url.pathname.replace(/^\/v\d+\/management/, '');
    const json = (body: string, status = 200) => r.fulfill({ status, body, contentType: 'application/json' });
    if (p === '/config') return json(JSON.stringify({ access: { 'api-keys': ['demo-key'] } }));
    if (p === '/credentials') return json(JSON.stringify({ files, observed_at: new Date().toISOString() }));
    if (p.endsWith('/api-call')) {
      const body = req.postDataJSON();
      const f = byIndex.get(body.auth_index ?? body.authIndex);
      if (f && body.url.includes('/oauth/usage')) return json(wrap(200, claudeUsage(f)));
      if (f && body.url.includes('/oauth/profile')) return json(wrap(200, { account: { has_claude_max: true }, organization: { organization_type: 'claude_max' } }));
      if (f && body.url.includes('/wham/usage')) return json(wrap(200, codexUsage(f)));
      return json(wrap(404, { error: 'not simulated' }));
    }
    if (url.origin.startsWith('http://demo.local')) return json('{}');
    return r.abort();
  });
  await page.goto('http://demo.local/demo.html');
  await page.locator('input[type=password]').fill('demo');
  await page.getByRole('button', { name: 'Connect', exact: true }).click();
  await page.locator('nav').waitFor();
  await page.goto(`http://demo.local/demo.html#${route}`);
  await page.waitForTimeout(2500);
  if (opts.click) { await page.getByRole(opts.click === 'Drain rate' ? 'radio' : 'button', { name: opts.click, exact: true }).click(); await page.waitForTimeout(500); }
  await page.mouse.move(2, 2);
  await page.screenshot({ path: `${out}/${file}`, fullPage: !!opts.full });
  await ctx.close();
  console.log('saved', file);
};
await shoot('/quota', 'quota-dark.png', 'dark');
await shoot('/quota', 'quota-light.png', 'light');
await shoot('/quota', 'quota-accounts.png', 'dark', { click: 'Accounts', full: true });
await shoot('/quota', 'quota-drain.png', 'dark', { click: 'Drain rate' });
await browser.close();
