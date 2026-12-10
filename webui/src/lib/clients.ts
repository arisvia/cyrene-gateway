// Downstream client-agent display names. The gateway reports the raw UA product
// token; this table prettifies the common ones, anything else falls through to
// generic title-casing so new tools render reasonably without a gateway release.
const CLIENT_DISPLAY_NAMES: Record<string, string> = {
  'claude-cli': 'Claude Code',
  codex_cli_rs: 'Codex CLI',
  opencode: 'OpenCode',
  aider: 'Aider',
  cursor: 'Cursor',
  cline: 'Cline',
  'roo-code': 'Roo Code',
  anthropic: 'Anthropic SDK',
  openai: 'OpenAI SDK',
  'google-genai': 'Gemini SDK',
  'python-requests': 'Python requests',
  'python-httpx': 'Python httpx',
  'go-http-client': 'Go HTTP',
  postmanruntime: 'Postman',
  insomnia: 'Insomnia',

  // Legacy catalog ids from before UA parsing; history rows still carry them.
  'claude-code': 'Claude Code',
  'codex-cli': 'Codex CLI',
  roocode: 'Roo Code',
  'anthropic-sdk': 'Anthropic SDK',
  'openai-sdk': 'OpenAI SDK',
  'gemini-sdk': 'Gemini SDK',
  'go-http': 'Go HTTP',
  'python-http': 'Python HTTP',
  'java-http': 'Java HTTP',
  'node-http': 'Node HTTP',
  lobechat: 'LobeChat',
  'open-webui': 'Open WebUI',
  'cherry-studio': 'Cherry Studio',
  chatwise: 'ChatWise',
  nextchat: 'NextChat',
  langchain: 'LangChain',
  hoppscotch: 'Hoppscotch',
  apifox: 'Apifox',
  apipost: 'ApiPost',
  httpie: 'HTTPie',
  wget: 'wget',
}

export type ClientLabelTranslator = (
  key: 'usage.clients.browser' | 'usage.clients.unknown' | 'usage.clients.other',
) => string

export function clientDisplayName(id: string | undefined | null, t: ClientLabelTranslator): string {
  if (!id) return '-'
  if (id === 'browser') return t('usage.clients.browser')
  if (id === 'unknown') return t('usage.clients.unknown')
  if (id === 'other') return t('usage.clients.other')
  const known = CLIENT_DISPLAY_NAMES[id]
  if (known) return known
  // Unknown product: title-case the token; dots/dashes become spaces.
  return id
    .replace(/[_.-]+/g, ' ')
    .split(' ')
    .filter(Boolean)
    .map(w => w.charAt(0).toUpperCase() + w.slice(1))
    .join(' ')
}

// clientDisplayWithVersion renders product and version together, e.g. "Claude Code
// 2.0.59".
export function clientDisplayWithVersion(
  id: string | undefined | null,
  version: string | undefined | null,
  t: ClientLabelTranslator,
): string {
  const name = clientDisplayName(id, t)
  if (!version) return name
  return `${name} ${version}`
}
