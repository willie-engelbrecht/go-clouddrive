# Security policy

## Reporting a vulnerability

Please don't open a public issue for a security problem. Report it privately
on GitHub instead: open the repository's **Security** tab and choose
**Report a vulnerability**. Only the maintainer sees the report.

Please include:

- what is affected: the server, the admin UI, the desktop client or the
  Android app, and the version (shown at the bottom of the admin menu, the
  tray menu, or the app's Settings);
- the steps to reproduce it, and what an attacker gains;
- a proof of concept, if you have one.

This is a project maintained in spare time, so there is no fixed response
time. You'll get a reply as soon as possible, and you'll be credited in the
fix unless you'd rather not be.

## Supported versions

Only the latest version on the `master` branch gets security fixes. Desktop
clients update themselves from the server, so a fix reaches them once the
server is updated. The Android app is updated by installing the new APK.

## Known limitations

These are known and described in the [guide](docs/GUIDE.md). They are not
vulnerabilities in themselves, but a way around them would be:

- **The server is trusted for client code.** Clients install updates from
  the server, so whoever controls the server can ship a client that leaks
  keys. Automatic updates can be turned off in the client's Settings.
- **Members' public keys are not verified.** When you invite someone to a
  shared folder or vault, a malicious server could hand out its own key and
  so read that folder.
- **Metadata is visible to the server.** Paths, sizes and timestamps are
  stored in plain text, except names inside vaults.
- **Shared folder keys and vault recovery copies are sealed with X25519,**
  which is not post-quantum. Data recorded now could be decrypted by a future
  quantum computer.
