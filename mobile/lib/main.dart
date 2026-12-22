import 'dart:async';

import 'package:flutter/material.dart';

import 'drive.dart';
import 'home.dart';
import 'lock.dart';
import 'signin.dart';

void main() => runApp(const CloudDriveApp());

const brand900 = Color(0xFF0D47A1);
const brand600 = Color(0xFF1E6FD9);

class CloudDriveApp extends StatelessWidget {
  const CloudDriveApp({super.key});

  @override
  Widget build(BuildContext context) {
    ThemeData theme(Brightness b) => ThemeData(
          colorScheme: ColorScheme.fromSeed(seedColor: brand600, brightness: b),
          useMaterial3: true,
        );
    return MaterialApp(
      title: 'Cloud Drive',
      theme: theme(Brightness.light),
      darkTheme: theme(Brightness.dark),
      home: const Root(),
    );
  }
}

/// Shows sign-in, the passphrase, or the files, as the account's state says.
class Root extends StatefulWidget {
  const Root({super.key});

  @override
  State<Root> createState() => _RootState();
}

class _RootState extends State<Root> {
  Map? status;
  StreamSubscription<String>? sub;

  /// The app lock: passed in this run of the app, and when the app was last left.
  bool unlocked = false;
  DateTime? leftAt;
  late final AppLifecycleListener life;

  @override
  void initState() {
    super.initState();
    load();
    sub = Drive.events.listen((e) {
      if (e == 'account') load();
    });
    life = AppLifecycleListener(
      onHide: () => leftAt = DateTime.now(),
      onShow: () {
        final left = leftAt;
        if (left != null && DateTime.now().difference(left) > const Duration(minutes: 1) && status?['appLock'] == true) {
          unlocked = false;
          Navigator.of(context).popUntil((r) => r.isFirst); // pages opened over the files would stay in sight
        }
        load(); // the lock may have been turned on or off meanwhile
      },
    );
  }

  @override
  void dispose() {
    sub?.cancel();
    life.dispose();
    super.dispose();
  }

  Future<void> load() async {
    final s = await Drive.status();
    if (mounted) {
      setState(() {
        status = s;
        if (s['appLock'] != true) unlocked = true; // so turning the lock on does not lock at once
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final s = status;
    if (s == null) return const Scaffold(body: Center(child: CircularProgressIndicator()));
    if (s['signedIn'] != true) return SignInPage(onDone: load);
    if (s['appLock'] == true && !unlocked) return LockPage(onUnlocked: () => setState(() => unlocked = true));
    if (s['unlocked'] != true) return PassphrasePage(username: s['username'] as String, onDone: load);
    return HomePage(status: s);
  }
}
