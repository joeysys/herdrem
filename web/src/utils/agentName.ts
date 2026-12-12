const AGENT_ALIASES: Record<string, string> = {
  antigravity: 'agy',
  'antigravity-cli': 'agy',
  antigravity_cli: 'agy',
  'claude-code': 'claude',
  claude_code: 'claude',
  'openai-codex': 'codex',
  openai_codex: 'codex',
  'gemini-cli': 'gemini',
  gemini_cli: 'gemini',
  'cursor-agent': 'cursor',
  cursor_agent: 'cursor',
  'github-copilot': 'copilot',
  github_copilot: 'copilot',
  'kiro-cli': 'kiro',
  kiro_cli: 'kiro',
}

/**
 * Normalizes backend-specific agent identifiers (e.g. herdr-core's "antigravity"
 * or "claude-code") to the canonical short names used by Herdr TUI ("agy", "claude").
 */
export function normalizeAgentName(raw: string | null | undefined): string {
  const trimmed = (raw || '').trim()
  if (!trimmed) return ''
  return AGENT_ALIASES[trimmed.toLowerCase()] ?? trimmed
}
