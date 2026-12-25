# How Lockling keeps files private

This page explains the design and, just as important, its limits.

## Keys

| Key | What it is | Where it lives |
|---|---|---|
| **Master key** | 32 random bytes made on your first Mac. Every file key comes from it. | This Mac's login keychain. Never sent anywhere in readable form. |
| **Password** | Chosen by you, at least 12 characters, and scored with [zxcvbn](https://github.com/trustelem/zxcvbn): it must need an estimated 10¹⁰ guesses or more (zxcvbn score 4). Your Google name and email, and words like "sealdrive", "google" and "drive", count as known to an attacker. | Only in your head. |
| **Recovery key** | 20 random bytes shown as 32 characters in 8 groups of 4 (Crockford base32: no I, L, O or U; `O`→`0`, `I`/`L`→`1` accepted). | Wherever you saved it. Shown once. |

`vault.json` sits in Google Drive's hidden app folder, or in `Sealdrive/.appdata/` in the selected R2 or B2 bucket or in the Lockling Dropbox app folder. It holds:

- the master key locked with your **password**: Argon2id (random 16-byte
  salt, 4 lanes), then AES-256-GCM. The cost is measured on the Mac where you
  set the password: it uses 512 MiB if one pass there takes a quarter of a
  second or less (otherwise 256 MiB), then adds passes until unlocking takes
  about a second, between 3 and 8 passes. It never goes below 3 passes at
  256 MiB. The vault ID and the
  memory setting are bound into the GCM additional data; changing any other
  setting changes the derived key, so the lock simply fails to open. Settings
  read from Drive are capped (at most 10 passes, 2 GiB, 16 lanes) so a
  damaged or crafted file can't hang the app;
- the master key locked with your **recovery key**: HKDF-SHA256 (salted with
  your Google account's Drive ID, the R2 account and bucket, the B2 account and bucket, or
  the Dropbox account ID) then AES-256-GCM;
- a 16-byte key check, so a wrong key is caught before the drive connects.

Next to the encrypted data, `Sealdrive/sealdrive.json` holds the vault ID and
nothing secret. If `vault.json` goes missing or is replaced, the app notices
that it doesn't match the files and stops, instead of making a new key over
existing files.

**Changing your password or recovery key** replaces `vault.json`. On Google Drive and
Backblaze B2, Lockling also deletes the earlier versions of that object, so the old password
and old recovery key stop working. Dropbox and R2 give Lockling no way to delete an old version,
so the old copy can stay in the provider's own version history for a while (Dropbox keeps
history for 30 days or more) and the old password still opens it. The master key itself stays the same: if
you think the master key itself leaked, changing the password doesn't help.
That needs a full re-encrypt, which isn't built yet.

On a new Mac you sign in to the same provider and storage location. The app reads `vault.json`, and your
password unlocks the master key. Forgot the password? The recovery key
unlocks it and you set a new password. Lose both and nobody can open your
files, including the author of this app.

## Files

Files are encrypted with [rclone's crypt format](https://rclone.org/crypt/),
unchanged, so any copy of rclone can read your files in an emergency (see
"Getting your files out" below):

- **Contents:** NaCl secretbox (XSalsa20-Poly1305) in 64 KiB blocks, each
  file with its own random nonce. Each block is authenticated, so a changed
  byte is detected.
- **Names:** file and folder names are encrypted with EME (AES-256), then
  base32. The rclone password and salt are derived from the master key with
  HKDF-SHA256.

OpenMount says it uses AES-256. Lockling keeps rclone's tested format instead
of inventing a new one. XSalsa20-Poly1305 is a modern authenticated cipher
with a 256-bit key; the difference doesn't make your files weaker.

## What your storage provider can see

Your storage provider cannot read file contents, file names, folder names.

Your storage provider can see:

- how many files and folders you have and how they're nested;
- each file's size, rounded up a little;
- when files are added or changed;
- that you use Lockling (the folder is called `Sealdrive`).

Anyone with write access to your cloud storage can delete or corrupt your encrypted
files. Reading the files requires the encryption key. A changed block inside a file fails its check and
won't open.

## Swapped, rolled-back and deleted files

rclone crypt checks each 64 KiB block, but on its own doesn't tie a file's
contents to its name or version. So Lockling keeps a **signed list of your
files** (the manifest) next to `vault.json`:

- Every encrypted file starts with a 24-byte random nonce, and every block
  of the file is bound to it. The manifest records each file's nonce and
  size under its encrypted path. When a file is opened, Lockling checks the
  nonce before handing over any data. A file swapped with another, or put
  back to an older version, has a different nonce and is refused.
- The manifest is split into 16 parts named by their SHA-256, plus an index
  signed with HMAC-SHA256 under a key derived from the master key. Creating
  a valid index requires your key.
- Each index has a sequence number. Every Mac remembers the highest one it
  has seen (in `~/Library/Application Support/Sealdrive/`), so an older
  index put back in Drive is refused, and the drive stays ejected.
- Moves, renames, deletes and restores from Recently Deleted update the
  list. Two Macs writing at the same time merge their changes.
- On Cloudflare R2, Backblaze B2 and Dropbox, Recently Deleted is a folder
  (`Sealdrive/trash/`) in your own storage. A delete moves the encrypted
  file there on the provider's side; nothing is decrypted or re-encrypted. A
  small record next to it holds the time of the delete and the file's
  encrypted path, never a plain name. The file keeps its place in the signed
  list under a private key, so a file swapped in the trash folder is refused
  when you restore it. Files stay for 30 days and count toward your storage.
- After connecting, Lockling compares the list with what is in Drive and
  shows files that were changed, added or deleted outside Lockling in the
  Drive tab. **Trust Current Files…** starts a new list from what is there
  now, for when you changed the files yourself.

Limits:

- A drive made before this feature is trusted as it is the first time it is
  connected (trust on first use). The same applies to a file the list
  doesn't know yet while that first scan runs.
- A Mac that has never connected has no "highest number" yet, so on that
  Mac a rolled-back list isn't caught on the very first connect.
- If two Macs save the list at the same instant, one can briefly miss the
  other's last change; it is written again on the next save.
- Someone who controls your Google account can still delete files. That is
  detected and shown, but can't be undone by Lockling.

## The weak spots, plainly

1. **Your password is the gate for new Macs.** `vault.json` sits in your
   Google Drive. Someone with access to your Google account can copy it and
   try to guess the password offline. Argon2id with 256 MiB makes each guess
   slow, but a short or reused password can still fall. Use a long passphrase.
2. **Opened files are kept unencrypted on this Mac.** Finder's copies of
   the files you open live in Lockling's Finder location under
   `~/Library/CloudStorage/`, as with any cloud drive. macOS removes them
   when the disk runs low, **Settings → Drive → Free Up Space Now** removes
   them at any time, and **Sign Out** or **Remove Lockling from Finder**
   removes them all. Files on their way to and from Drive are staged in
   `~/Library/Application Support/Sealdrive Staging/` (left out of backups, cleared an hour after
   use, deleted on sign-out). Files still waiting to upload when Lockling
   quits stay there, unencrypted, until they have uploaded. Turn on **FileVault** so the disk itself is
   encrypted.
3. **The Finder link is a File Provider extension.** Finder talks to a
   small sandboxed extension inside the app. It holds no keys: it asks the
   engine for files over HTTP on 127.0.0.1, with a random token that
   changes every time the engine starts. The engine writes the port and
   token to `~/Library/Application Support/Sealdrive/fp-endpoint.json`,
   readable only by you; the extension may read that one folder and nothing
   else of yours. There is no network file server any more, so other
   accounts on this Mac can't connect to the drive.

   What remains: a program running as you can read that file and ask the
   engine for files, just as it could open them in Finder. macOS asks
   before an app reads another app's cloud folder, but the token file has
   no such prompt. Lock your Mac and don't run software you don't trust.

   An ad-hoc signed File Provider extension works without a paid Apple
   Developer account: it needs no App Group, only the app sandbox, the
   network client right and one read-only file exception (checked on
   macOS 26). Older versions of
   this page said otherwise; that was wrong.
4. **This Mac's keychain holds the master key.** Anyone who can use your
   unlocked Mac account can open the drive. Lock your Mac.
5. **Unsigned builds.** The app isn't notarized by Apple. Build it yourself
   from source if you want to be sure what you run.
6. **Swaps and rollbacks are caught, with limits.** See "Swapped,
   rolled-back and deleted files" above for the first-connect cases it
   can't cover.
7. **Secrets in memory.** The master key, password and Google token pass
   through the engine as ordinary Go strings and JSON, which Go can't
   reliably wipe. Anything that can read the engine's memory can read them.
8. **The engine's messages** are kept in memory only, never written to disk.
   Settings > Copy Diagnostics copies them; they can contain decrypted file names.
9. **No independent audit.** The code is open for review; it hasn't had a
   professional one yet. An AI-assisted review was done and its findings
   fixed or listed here.

## Getting your files out without the app

Because the format is plain rclone crypt, you can read your files with stock
rclone. The engine derives the rclone password and salt as
`base64url(HKDF-SHA256(masterKey, info))` with the info strings
`sealdrive rclone password v1` and `sealdrive rclone salt v1`; see
`engine/internal/vault`. A small export command is on the roadmap.

## Reporting a problem

Please report security issues privately to the repository owner rather than
in a public issue.
