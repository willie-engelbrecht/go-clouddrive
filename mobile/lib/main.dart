import 'dart:async';

import 'package:flutter/material.dart';

import 'drive.dart';
import 'home.dart';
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

  @override
  void initState() {
    super.initState();
    load();
    sub = Drive.events.listen((e) {
      if (e == 'account') load();
    });
  }

  @override
  void dispose() {
    sub?.cancel();
    super.dispose();
  }

  Future<void> load() async {
    final s = await Drive.status();
    if (mounted) setState(() => status = s);
  }

  @override
  Widget build(BuildContext context) {
    final s = status;
    if (s == null) return const Scaffold(body: Center(child: CircularProgressIndicator()));
    if (s['signedIn'] != true) return SignInPage(onDone: load);
    if (s['unlocked'] != true) return PassphrasePage(username: s['username'] as String, onDone: load);
    return HomePage(status: s);
  }
}
