import 'package:flutter/material.dart';
import 'package:mobile_scanner/mobile_scanner.dart';

import 'drive.dart';

/// Signs in: by scanning the QR code of the desktop app ("Connect a phone…"),
/// or with the server, username and a token typed in.
class SignInPage extends StatefulWidget {
  final VoidCallback onDone;
  const SignInPage({super.key, required this.onDone});

  @override
  State<SignInPage> createState() => _SignInPageState();
}

class _SignInPageState extends State<SignInPage> {
  final url = TextEditingController(text: 'https://');
  final user = TextEditingController();
  final token = TextEditingController();
  String? error;
  bool busy = false;

  @override
  void initState() {
    super.initState();
    Drive.settings().then((s) {
      if ((s['serverUrl'] as String).isNotEmpty) url.text = s['serverUrl'] as String;
    });
  }

  Future<void> run(Future<void> Function() f) async {
    setState(() {
      busy = true;
      error = null;
    });
    try {
      await f();
      widget.onDone();
    } catch (e) {
      if (mounted) setState(() => error = e.toString());
    } finally {
      if (mounted) setState(() => busy = false);
    }
  }

  /// Manual sign-in: a self-signed certificate is shown to confirm first.
  Future<void> manual() => run(() async {
        final u = url.text.trim();
        var pin = '';
        if (u.startsWith('https://')) {
          final fp = await Drive.fingerprint(u);
          if (fp != null) {
            if (!mounted) return;
            final ok = await showDialog<bool>(
              context: context,
              builder: (c) => AlertDialog(
                title: const Text('Trust this server?'),
                content: Text('The server uses a certificate that is not signed by a known authority. '
                    'Trust it only if this fingerprint matches the one in your server\'s admin page:\n\n${groups(fp)}'),
                actions: [
                  TextButton(onPressed: () => Navigator.pop(c, false), child: const Text('Cancel')),
                  FilledButton(onPressed: () => Navigator.pop(c, true), child: const Text('Trust')),
                ],
              ),
            );
            if (ok != true) throw DriveError('cancel', 'Not signed in: the certificate was not trusted.', null);
            pin = fp;
          }
        }
        await Drive.signIn(u, user.text.trim(), token: token.text.trim(), pin: pin);
      });

  Future<void> scan() async {
    final p = await Navigator.push<Pairing>(context, MaterialPageRoute(builder: (_) => const ScanPage()));
    if (p == null) return;
    await run(() => Drive.signIn(p.server, p.username, code: p.code, pin: p.fingerprint));
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Sign in to Cloud Drive')),
      body: ListView(padding: const EdgeInsets.all(20), children: [
        Image.asset('assets/icon.png', height: 96),
        const SizedBox(height: 16),
        const Text('On your computer, open the Go-CloudDrive tray menu and choose "Connect a phone…", then scan the code.'),
        const SizedBox(height: 12),
        FilledButton.icon(
          onPressed: busy ? null : scan,
          icon: const Icon(Icons.qr_code_scanner),
          label: const Text('Scan QR code'),
        ),
        const SizedBox(height: 28),
        Text('Or enter the details', style: Theme.of(context).textTheme.titleMedium),
        const SizedBox(height: 8),
        TextField(controller: url, keyboardType: TextInputType.url, decoration: const InputDecoration(labelText: 'Server address')),
        TextField(controller: user, autocorrect: false, decoration: const InputDecoration(labelText: 'Username')),
        TextField(controller: token, autocorrect: false, decoration: const InputDecoration(labelText: 'Token (from your admin)')),
        const SizedBox(height: 16),
        OutlinedButton(onPressed: busy ? null : manual, child: const Text('Sign in')),
        if (busy) const Padding(padding: EdgeInsets.all(16), child: Center(child: CircularProgressIndicator())),
        if (error != null) Padding(padding: const EdgeInsets.only(top: 16), child: Text(error!, style: TextStyle(color: Theme.of(context).colorScheme.error))),
      ]),
    );
  }
}

String groups(String hex) => RegExp('.{1,4}').allMatches(hex.toUpperCase()).map((m) => m.group(0)).join(' ');

/// Scans a pairing QR code.
class ScanPage extends StatefulWidget {
  const ScanPage({super.key});

  @override
  State<ScanPage> createState() => _ScanPageState();
}

class _ScanPageState extends State<ScanPage> {
  bool done = false;

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: const Text('Scan the code')),
      body: MobileScanner(
        onDetect: (capture) {
          if (done) return;
          for (final b in capture.barcodes) {
            final p = Pairing.parse(b.rawValue ?? '');
            if (p != null) {
              done = true;
              Navigator.pop(context, p);
              return;
            }
          }
        },
      ),
    );
  }
}

/// Asks for the encryption passphrase, which unlocks the keys on this phone.
class PassphrasePage extends StatefulWidget {
  final String username;
  final VoidCallback onDone;
  const PassphrasePage({super.key, required this.username, required this.onDone});

  @override
  State<PassphrasePage> createState() => _PassphrasePageState();
}

class _PassphrasePageState extends State<PassphrasePage> {
  final pass = TextEditingController();
  String? error;
  bool busy = false;

  Future<void> unlock() async {
    setState(() {
      busy = true;
      error = null;
    });
    try {
      await Drive.unlock(pass.text);
      widget.onDone();
    } catch (e) {
      if (mounted) setState(() => error = e.toString());
    } finally {
      if (mounted) setState(() => busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    return Scaffold(
      appBar: AppBar(title: Text('Welcome, ${widget.username}')),
      body: ListView(padding: const EdgeInsets.all(20), children: [
        const Text('Your files are encrypted on your devices. Enter your encryption passphrase '
            '(the one you chose in the Go-CloudDrive app on your computer) to open them here.'),
        const SizedBox(height: 12),
        TextField(
          controller: pass,
          obscureText: true,
          autofocus: true,
          onSubmitted: (_) => unlock(),
          decoration: const InputDecoration(labelText: 'Encryption passphrase'),
        ),
        const SizedBox(height: 16),
        FilledButton(onPressed: busy ? null : unlock, child: const Text('Unlock')),
        if (busy) const Padding(padding: EdgeInsets.all(16), child: Center(child: CircularProgressIndicator())),
        if (error != null) Padding(padding: const EdgeInsets.only(top: 16), child: Text(error!, style: TextStyle(color: Theme.of(context).colorScheme.error))),
        const SizedBox(height: 24),
        TextButton(onPressed: busy ? null : () async {
          await Drive.signOut();
          widget.onDone();
        }, child: const Text('Sign out')),
      ]),
    );
  }
}
