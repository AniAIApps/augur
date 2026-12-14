import pluginJson from './plugin.json';

/**
 * Assistant name and logo, configurable per organisation via the app's jsonData.branding
 * (settings page or apps.yaml provisioning, where Grafana expands $ENV_VARS).
 *
 * Grafana reads plugin.json once at startup, so the plugin's catalog name and logo, the nav entry,
 * the sidebar title and the extension link titles cannot follow these settings; they use plugin.json's name.
 */
export interface BrandingSettings {
  /** Display name, e.g. "Acme Assistant". Default "Augur". */
  name?: string;
  /** Logo shown in the chat: https URL, path on this Grafana (/public/...), or data:image URI. Default: the bundled logo. */
  logoUrl?: string;
}

export interface Branding {
  name: string;
  logoUrl: string;
}

export const DEFAULT_ASSISTANT_NAME = 'Augur';
export const DEFAULT_LOGO_URL = `public/plugins/${pluginJson.id}/img/logo.svg`;
/** Name used where Grafana needs it at load time (nav, sidebar, extension links): plugin.json's name. */
export const STATIC_NAME: string = pluginJson.name;

const MAX_NAME_LENGTH = 40;

/** One short line: no control characters or newlines (the name goes into the system prompt). */
export function cleanName(raw?: string): string | undefined {
  const name = (raw ?? '')
    .replace(/[\u0000-\u001f\u007f]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim()
    .slice(0, MAX_NAME_LENGTH)
    .trim();
  return name || undefined;
}

/** Accepts http(s) URLs, absolute or Grafana-relative paths and data:image URIs; anything else is ignored. */
export function cleanLogoUrl(raw?: string): string | undefined {
  const url = (raw ?? '').trim();
  if (!url) {
    return undefined;
  }
  if (
    /^https?:\/\//i.test(url) ||
    /^data:image\//i.test(url) ||
    (/^\/(?!\/)/.test(url) && !/^\/\\/.test(url)) ||
    /^public\//.test(url)
  ) {
    return url;
  }
  return undefined;
}

export function resolveBranding(b?: BrandingSettings): Branding {
  return { name: cleanName(b?.name) ?? DEFAULT_ASSISTANT_NAME, logoUrl: cleanLogoUrl(b?.logoUrl) ?? DEFAULT_LOGO_URL };
}

// The branding of the current org, set when the app settings load. Used by code that runs outside React
// (dashboard save messages, reports) so callers need not thread it through.
let current: Branding = resolveBranding();

export function setBranding(b?: BrandingSettings) {
  current = resolveBranding(b);
}

export function branding(): Branding {
  return current;
}
