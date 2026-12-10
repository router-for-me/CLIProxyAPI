import antigravity from '@/assets/icons/antigravity.svg';
import claude from '@/assets/icons/claude.svg';
import codex from '@/assets/icons/codex.svg';
import copilot from '@/assets/icons/copilot.svg';
import devin from '@/assets/icons/devin.svg';
import devinDark from '@/assets/icons/devin-dark.svg';
import gemini from '@/assets/icons/gemini.svg';
import grok from '@/assets/icons/grok.svg';
import grokDark from '@/assets/icons/grok-dark.svg';
import kimiTileWhite from '@/assets/icons/kimi-tile-white.svg';
import kimiTileBlack from '@/assets/icons/kimi-tile-black.svg';
import meta from '@/assets/icons/meta.svg';
import openaiDark from '@/assets/icons/openai-dark.svg';
import openaiLight from '@/assets/icons/openai-light.svg';
import qwen from '@/assets/icons/qwen.svg';
import vertex from '@/assets/icons/vertex.svg';
import iflow from '@/assets/icons/iflow.svg';
import { useTheme } from '~/lib/theme';

export interface ProviderMeta {
  label: string;
  color: string;
  icon?: { dark: string; light: string };
}

const same = (src: string) => ({ dark: src, light: src });

/** Every provider the UI knows how to name and draw. Unknown types fall back to their id. */
export const PROVIDERS: Record<string, ProviderMeta> = {
  claude: { label: 'Claude', color: 'var(--claude)', icon: same(claude) },
  antigravity: { label: 'Antigravity', color: 'var(--antigravity)', icon: same(antigravity) },
  codex: { label: 'Codex', color: 'var(--codex)', icon: same(codex) },
  xai: { label: 'xAI', color: 'var(--xai)', icon: { dark: grokDark, light: grok } },
  kimi: { label: 'Kimi', color: 'var(--kimi)', icon: { dark: kimiTileWhite, light: kimiTileBlack } },
  devin: { label: 'Devin', color: 'var(--devin)', icon: { dark: devinDark, light: devin } },
  meta: { label: 'Muse (Meta)', color: 'var(--meta)', icon: same(meta) },
  copilot: { label: 'GitHub Copilot', color: 'var(--copilot)', icon: same(copilot) },
  gemini: { label: 'Gemini', color: 'var(--codex)', icon: same(gemini) },
  'gemini-cli': { label: 'Gemini CLI', color: 'var(--codex)', icon: same(gemini) },
  vertex: { label: 'Vertex', color: 'var(--codex)', icon: same(vertex) },
  openai: { label: 'OpenAI', color: 'var(--text-2)', icon: { dark: openaiDark, light: openaiLight } },
  qwen: { label: 'Qwen', color: 'var(--antigravity)', icon: same(qwen) },
  iflow: { label: 'iFlow', color: 'var(--antigravity)', icon: same(iflow) },
  kiro: { label: 'Kiro', color: 'var(--kiro)' },
  plugin: { label: 'Plugin', color: 'var(--plugin)' },
};

export const providerMeta = (type: string): ProviderMeta =>
  PROVIDERS[type] ?? { label: type || 'Unknown', color: 'var(--muted)' };

export function ProviderIcon({ type, size = 16 }: { type: string; size?: number }) {
  const theme = useTheme((s) => s.theme);
  const meta = providerMeta(type);
  if (!meta.icon) {
    return (
      <span
        aria-hidden="true"
        style={{
          width: size,
          height: size,
          borderRadius: 4,
          background: 'var(--raised)',
          display: 'inline-grid',
          placeItems: 'center',
          fontSize: size * 0.6,
          fontWeight: 600,
          color: 'var(--muted)',
          flex: 'none',
        }}
      >
        {meta.label.charAt(0).toUpperCase()}
      </span>
    );
  }
  return <img src={meta.icon[theme]} width={size} height={size} alt="" style={{ flex: 'none' }} />;
}
