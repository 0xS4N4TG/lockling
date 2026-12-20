# Lockling

**[lockling.space](https://lockling.space)**: the actually open OpenMount.

[![Latest release](https://img.shields.io/github/v/release/0xS4N4TG/lockling)](https://github.com/0xS4N4TG/lockling/releases/latest)
[![License: GPL-3.0](https://img.shields.io/badge/license-GPL--3.0-blue)](LICENSE)
![macOS 13+](https://img.shields.io/badge/macOS-13%2B-black)

![Lockling in Finder: browsing, what Google sees, streaming a 38 GB file, a share link and Recently Deleted](docs/media/demo.gif)

<sub>[Watch with sound on X](https://x.com/0xs4n4tg/status/2132555138384715850)</sub>

Your cloud provider can read every file you upload, and so can anyone who gets into your account. Lockling encrypts files and their names on your Mac before they leave it, then shows the result as a normal drive in Finder. The cloud only ever stores scrambled data.

It works with your own Google Drive, Cloudflare R2, Dropbox or Backblaze B2. Bring the cloud you already pay for. Free and open source (GPL-3.0).

- Files and names are encrypted on your Mac before upload.
- Files take no space until opened, and big files stream.
- Deleted files wait 30 days in Recently Deleted, kept in your own storage.
- Open your vault on another Mac with your password. Quick search is available with ⌃⌥O.
- Expiring share links and version history (Google Drive for now).

| | Google Drive | Cloudflare R2 | Dropbox | Backblaze B2 |
|---|:-:|:-:|:-:|:-:|
| Encrypted drive in Finder | ✓ | ✓ | ✓ | ✓ |
| Recently Deleted (30 days) | ✓ | ✓ | ✓ | ✓ |
| Share links | ✓ | not yet | not yet | not yet |
| Version history | ✓ | – | – | – |
| Free storage | 15 GB | 10 GB | 2 GB | 10 GB |

## Install

Download from [lockling.space](https://lockling.space), drag it to Applications, then run:

```sh
xattr -dr com.apple.quarantine /Applications/Lockling.app
```

The app isn't notarized yet, so macOS blocks the first open without this. Then turn Lockling on in
**System Settings → General → Login Items & Extensions → File Providers**, open it and pick your cloud:

- Google Drive signs in with Google. See [Google Drive setup](docs/google-setup.md) for the
  maintainer configuration.
- Dropbox signs in through the browser and uses its own app folder. See
  [Dropbox setup](docs/dropbox-setup.md) for the maintainer configuration.
- Backblaze B2 takes an Application Key you make in Backblaze. See
  [Backblaze B2 setup](docs/backblaze-setup.md).
- Cloudflare R2 uses browser OAuth and a bucket picker. See
  [Cloudflare R2 setup](docs/cloudflare-setup.md) for supported operations and the
  maintainer configuration.

## Build

Needs Xcode, XcodeGen (`brew install xcodegen`) and Go 1.26+.

```sh
cp config/google.env.example config/google.env   # see docs/google-setup.md
scripts/test.sh                                  # engine tests
NATIVE=1 scripts/build-app.sh                    # → build/Lockling.app
```

- `app/`: the Mac app and its Finder extension (SwiftUI, File Provider).
- `engine/`: Go engine (rclone crypt + Google Drive, Dropbox, Backblaze B2 or Cloudflare R2), bundled in the app.
- `site/`: the website and share-link page (Next.js on Cloudflare).

## Limits

- Your storage provider sees the folder structure and encrypted sizes. See [docs/security.md](docs/security.md).
- Opened files sit unencrypted on your Mac like any cloud drive's. Use FileVault.

GPL-3.0, see [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
