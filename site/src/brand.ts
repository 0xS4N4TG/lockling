// The one place the product name, domain and repo live. A rename is a
// one-line change here; every page, title and meta tag reads from it.
export const BRAND = {
  name: "Lockling",
  // The main address. actuallyopenmount.space still serves the same site:
  // installed apps check it for updates and older share links point there.
  domain: "lockling.space",
  repo: "https://github.com/0xS4N4TG/lockling",
  // The app's folder in My Drive keeps its original name so existing
  // drives keep working after the rename.
  driveFolder: "Sealdrive",
} as const;

export const LINKS = {
  repo: BRAND.repo,
  // Straight to the newest DMG. Every release must attach a file named Lockling.dmg.
  download: `${BRAND.repo}/releases/latest/download/Lockling.dmg`,
  releases: `${BRAND.repo}/releases`,
  issues: `${BRAND.repo}/issues`,
  author: "https://x.com/0xS4N4TG",
  coffee: "https://buymeacoffee.com/0xs4n4tg",
} as const;

export const REQUIREMENTS = "macOS 13 or later";
export const APP_BUNDLE = `${BRAND.name}.app`;
export const SITE_URL = `https://${BRAND.domain}`;
