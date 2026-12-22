import 'package:flutter/material.dart';
import 'package:local_auth/local_auth.dart';

import 'drive.dart';
import 'home.dart';
import 'lock.dart';

/// The menu at the top left.
class AppDrawer extends StatelessWidget {
  final Map status;
  final List<Space> spaces;
  const AppDrawer({super.key, required this.status, required this.spaces});

  @override
  Widget build(BuildContext context) {
    final anyUnlocked = spaces.any((s) => s.vault && s.unlocked);
    return Drawer(
      child: SafeArea(
        child: ListView(children: [
          ListTile(
            leading: Image.asset('assets/icon.png', width: 40),
            title: const Text('Cloud Drive', style: TextStyle(fontWeight: FontWeight.bold)),
            subtitle: Text('${status['username']}\n${status['serverUrl']}'),
            isThreeLine: true,
          ),
          const Divider(),
          ListTile(
            leading: const Icon(Icons.offline_pin_outlined),
            title: const Text('Offline files'),
            onTap: () {
              Navigator.pop(context);
              Navigator.push(context, MaterialPageRoute(builder: (_) => const OfflinePage()));
            },
          ),
          if (anyUnlocked)
            ListTile(
              leading: const Icon(Icons.lock_outline),
              title: const Text('Lock vaults now'),
              onTap: () {
                Navigator.pop(context);
                Drive.lockVaults();
              },
            ),
          ListTile(
            leading: const Icon(Icons.settings_outlined),
            title: const Text('Settings'),
            onTap: () {
              Navigator.pop(context);
              Navigator.push(context, MaterialPageRoute(builder: (_) => SettingsPage(status: status)));
            },
          ),
        ]),
      ),
    );
  }
}

/// The files and folders kept on this phone.
class OfflinePage extends StatelessWidget {
  const OfflinePage({super.key});

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Offline files')),
      body: ItemGrid(
        load: (o, n) async => (await Drive.call<List>('pinned')).skip(o).take(n).map((m) => Item.fromMap(m as Map)).toList(),
        onTap: (i) async {
          if (i.isDir) return;
          try {
            await Drive.open(i);
          } catch (e) {
            if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(e.toString())));
          }
        },
        onLongPress: (i) async {
          await Drive.setOffline(i, false);
          if (context.mounted) ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text('${i.name} is no longer kept offline.')));
        },
        empty: 'Nothing is kept offline yet. Long-press a file or folder and choose "Make available offline".',
      ),
    );
  }
}

class SettingsPage extends StatefulWidget {
  final Map status;
  const SettingsPage({super.key, required this.status});

  @override
  State<SettingsPage> createState() => _SettingsPageState();
}

class _SettingsPageState extends State<SettingsPage> {
  Map? s;

  @override
  void initState() {
    super.initState();
    Drive.settings().then((v) => setState(() => s = v));
    LocalAuthentication().isDeviceSupported().then((v) {
      if (mounted) setState(() => canLock = v);
    });
  }

  /// Whether the phone can check who is there: a fingerprint, face or screen lock is set up.
  bool canLock = false;

  /// Turning the lock on asks for a scan first, so it is known to work.
  Future<void> setAppLock(bool on) async {
    if (on && !await authenticate('Confirm to turn on the app lock')) return;
    await set('appLock', on);
  }

  Future<void> set(String key, Object value) async {
    await Drive.setSetting(key, value);
    final v = await Drive.settings();
    setState(() => s = v);
  }

  @override
  Widget build(BuildContext context) {
    final s = this.s;
    return Scaffold(
      appBar: AppBar(title: const Text('Settings')),
      body: s == null
          ? const Center(child: CircularProgressIndicator())
          : ListView(padding: EdgeInsets.only(bottom: 16 + MediaQuery.paddingOf(context).bottom), children: [
              const _Header('Server'),
              _Card(ListTile(title: const Text('Server'), subtitle: Text(s['serverUrl'] as String))),
              _Card(ListTile(title: const Text('Signed in as'), subtitle: Text(s['username'] as String))),
              if ((s['pin'] as String).isNotEmpty)
                _Card(ListTile(title: const Text('Trusted certificate'), subtitle: Text(s['pin'] as String, style: const TextStyle(fontSize: 11)))),
              _Card(ListTile(
                leading: const Icon(Icons.logout),
                title: const Text('Sign out'),
                subtitle: const Text('To use another server or account, sign out, then sign in by QR code or by hand.'),
                onTap: () async {
                  final ok = await showDialog<bool>(
                    context: context,
                    builder: (c) => AlertDialog(
                      title: const Text('Sign out?'),
                      content: const Text('Offline copies and previews are removed from this phone. Uploads not finished yet are lost.'),
                      actions: [
                        TextButton(onPressed: () => Navigator.pop(c, false), child: const Text('Cancel')),
                        FilledButton(onPressed: () => Navigator.pop(c, true), child: const Text('Sign out')),
                      ],
                    ),
                  );
                  if (ok != true) return;
                  await Drive.signOut();
                  if (context.mounted) Navigator.popUntil(context, (r) => r.isFirst);
                },
              )),
              const _Header('App lock'),
              _Card(SwitchListTile(
                title: const Text('Unlock with fingerprint or face'),
                subtitle: Text(canLock
                    ? 'When the app opens, and when you come back to it after more than a minute. The screen lock (PIN or pattern) works too.'
                    : 'Set up a fingerprint, face unlock or a screen lock in the phone\'s settings first.'),
                value: s['appLock'] as bool,
                onChanged: canLock || s['appLock'] as bool ? setAppLock : null,
              )),
              const _Header('Network and battery'),
              _Card(SwitchListTile(
                title: const Text('Previews on Wi-Fi only'),
                subtitle: const Text('A preview needs the file to be downloaded once.'),
                value: s['previewsWifiOnly'] as bool,
                onChanged: (v) => set('previewsWifiOnly', v),
              )),
              _Card(SwitchListTile(
                title: const Text('Update offline files on Wi-Fi only'),
                value: s['offlineWifiOnly'] as bool,
                onChanged: (v) => set('offlineWifiOnly', v),
              )),
              _Card(ListTile(
                title: const Text('Update offline files every'),
                trailing: DropdownButton<int>(
                  value: s['refreshHours'] as int,
                  underline: const SizedBox(),
                  items: [for (final h in [1, 3, 6, 12, 24]) DropdownMenuItem(value: h, child: Text('$h hour${h == 1 ? '' : 's'}'))],
                  onChanged: (v) => set('refreshHours', v!),
                ),
              )),
              const _Header('Vaults'),
              _Card(ListTile(
                title: const Text('Lock vaults after leaving the app'),
                trailing: DropdownButton<int>(
                  value: s['vaultLockMinutes'] as int,
                  underline: const SizedBox(),
                  items: [
                    for (final m in [1, 5, 15, 60]) DropdownMenuItem(value: m, child: Text('$m min')),
                    const DropdownMenuItem(value: 0, child: Text('When it closes')),
                  ],
                  onChanged: (v) => set('vaultLockMinutes', v!),
                ),
              )),
              const _Header('About'),
              _Card(ListTile(title: const Text('Version'), subtitle: Text('${widget.status['version'] ?? ''}'))),
            ]),
    );
  }
}

/// One setting with its description, set apart from the next.
class _Card extends StatelessWidget {
  final Widget child;
  const _Card(this.child);

  @override
  Widget build(BuildContext context) => Card(
        margin: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
        clipBehavior: Clip.antiAlias,
        child: child,
      );
}

class _Header extends StatelessWidget {
  final String text;
  const _Header(this.text);

  @override
  Widget build(BuildContext context) => Padding(
        padding: const EdgeInsets.fromLTRB(16, 20, 16, 4),
        child: Text(text, style: TextStyle(color: Theme.of(context).colorScheme.primary, fontWeight: FontWeight.bold)),
      );
}
