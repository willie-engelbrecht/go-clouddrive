import 'package:flutter/material.dart';
import 'package:local_auth/local_auth.dart';

/// Asks for a fingerprint or face, or the screen lock as a fallback. False if
/// cancelled or not possible.
Future<bool> authenticate(String reason) async {
  try {
    return await LocalAuthentication().authenticate(localizedReason: reason, persistAcrossBackgrounding: true);
  } on Exception {
    return false;
  }
}

/// Shown instead of the files while the app lock is on and not yet passed.
class LockPage extends StatefulWidget {
  final VoidCallback onUnlocked;
  const LockPage({super.key, required this.onUnlocked});

  @override
  State<LockPage> createState() => _LockPageState();
}

class _LockPageState extends State<LockPage> {
  bool busy = false;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addPostFrameCallback((_) => unlock());
  }

  Future<void> unlock() async {
    if (busy) return;
    setState(() => busy = true);
    final ok = await authenticate('Unlock Cloud Drive');
    if (!mounted) return;
    setState(() => busy = false);
    if (ok) widget.onUnlocked();
  }

  @override
  Widget build(BuildContext context) => Scaffold(
        body: Center(
          child: Column(mainAxisSize: MainAxisSize.min, children: [
            Image.asset('assets/icon.png', width: 96),
            const SizedBox(height: 24),
            Text('Cloud Drive is locked', style: Theme.of(context).textTheme.titleLarge),
            const SizedBox(height: 24),
            FilledButton.icon(onPressed: busy ? null : unlock, icon: const Icon(Icons.fingerprint), label: const Text('Unlock')),
          ]),
        ),
      );
}
