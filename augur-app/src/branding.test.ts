import {
  cleanLogoUrl,
  cleanName,
  DEFAULT_ASSISTANT_NAME,
  DEFAULT_LOGO_URL,
  resolveBranding,
  setBranding,
} from './branding';
import { buildSystemPrompt } from './agent/prompts';
import { buildReport } from './report';

describe('branding', () => {
  it('defaults to Augur and the bundled logo', () => {
    expect(resolveBranding()).toEqual({ name: DEFAULT_ASSISTANT_NAME, logoUrl: DEFAULT_LOGO_URL });
    expect(resolveBranding({ name: '  ', logoUrl: '' })).toEqual({ name: 'Augur', logoUrl: DEFAULT_LOGO_URL });
  });

  it('keeps the name to one short line', () => {
    expect(cleanName('  Acme\n  Assistant\t')).toBe('Acme Assistant');
    expect(cleanName('x'.repeat(100))).toHaveLength(40);
  });

  it('accepts only image-safe logo URLs', () => {
    expect(cleanLogoUrl('https://cdn.example.com/logo.png')).toBe('https://cdn.example.com/logo.png');
    expect(cleanLogoUrl('/public/img/acme.svg')).toBe('/public/img/acme.svg');
    expect(cleanLogoUrl('data:image/svg+xml;base64,AAAA')).toBe('data:image/svg+xml;base64,AAAA');
    expect(cleanLogoUrl('javascript:alert(1)')).toBeUndefined();
    expect(cleanLogoUrl('//evil.example.com/x.png')).toBeUndefined();
    expect(cleanLogoUrl('data:text/html,hi')).toBeUndefined();
  });

  it('falls back to the default logo for a rejected URL', () => {
    expect(resolveBranding({ name: 'Acme', logoUrl: 'ftp://x' })).toEqual({ name: 'Acme', logoUrl: DEFAULT_LOGO_URL });
  });

  it('names the assistant in the system prompt', () => {
    const base = { mode: 'chat' as const, now: 0, range: { from: 0, to: 1 }, datasources: [] };
    expect(buildSystemPrompt(base)).toMatch(/^You are Augur,/);
    expect(buildSystemPrompt({ ...base, assistantName: 'Acme\nAssistant' })).toMatch(/^You are Acme Assistant,/);
  });

  it('uses the configured name in reports', () => {
    setBranding({ name: 'Acme Assistant' });
    try {
      const md = buildReport({
        title: 't',
        question: 'q',
        range: { from: 0, to: 1 },
        finalAnswer: 'a',
        findings: [],
        queries: [],
        generatedAt: 0,
      });
      expect(md).toContain('with Acme Assistant in Grafana');
    } finally {
      setBranding();
    }
  });
});
