import 'dart:async';

import 'package:flutter/services.dart';

/// A file or folder, as the core lists it.
class Item {
  final int space;
  final String path, name, kind;
  final bool isDir, starred, offline;
  final int size, mtime;
  final String? thumb;

  Item.fromMap(Map m)
      : space = m['space'] as int,
        path = m['path'] as String,
        name = m['name'] as String,
        kind = m['kind'] as String,
        isDir = m['isDir'] as bool,
        starred = m['starred'] as bool,
        offline = m['offline'] as bool,
        size = m['size'] as int,
        mtime = m['mtime'] as int,
        thumb = m['thumb'] as String?;
}

/// A space: the user's own files, a shared folder or a vault.
class Space {
  final int id;
  final String name, kind, role;
  final bool readOnly, vault, unlocked;

  Space.fromMap(Map m)
      : id = m['id'] as int,
        name = m['name'] as String,
        kind = m['kind'] as String,
        role = m['role'] as String,
        readOnly = m['readOnly'] as bool,
        vault = m['vault'] as bool,
        unlocked = m['unlocked'] as bool;

  bool get personal => kind == 'personal';
}

/// An error of the core, with a message for the user.
class DriveError implements Exception {
  final String code, message;
  final Object? details;
  DriveError(this.code, this.message, this.details);
  @override
  String toString() => message;
}

/// The Kotlin core (Drive.kt), through MainActivity's channels.
class Drive {
  static const _m = MethodChannel('gocd/drive');
  static const _e = EventChannel('gocd/events');
  static final Stream<String> events = _e.receiveBroadcastStream().map((e) => e as String).asBroadcastStream();

  static Future<T> call<T>(String method, [Map<String, Object?>? args]) async {
    try {
      return await _m.invokeMethod<T>(method, args) as T;
    } on PlatformException catch (e) {
      throw DriveError(e.code, e.message ?? e.code, e.details);
    }
  }

  static Future<Map> status() => call<Map>('status');
  static Future<Map> settings() => call<Map>('settings');
  static Future<void> setSetting(String key, Object value) => call('setSetting', {'key': key, 'value': value});

  /// The fingerprint of a server's certificate if the phone does not trust it already, else null.
  static Future<String?> fingerprint(String url) => call<String?>('fingerprint', {'url': url});

  static Future<Map> signIn(String url, String username, {String token = '', String code = '', String pin = ''}) =>
      call<Map>('signIn', {'url': url, 'username': username, 'token': token, 'code': code, 'pin': pin});
  static Future<Map> unlock(String passphrase) => call<Map>('unlock', {'passphrase': passphrase});
  static Future<void> signOut() => call('signOut');
  static Future<void> refresh() => call('refresh');

  static Future<List<Space>> spaces() async =>
      (await call<List>('spaces')).map((m) => Space.fromMap(m as Map)).toList();

  static Future<List<Item>> list(int space, String parent, String sort, bool asc, String kind, int offset, int limit) async =>
      (await call<List>('list', {
        'space': space, 'parent': parent, 'sort': sort, 'asc': asc, 'kind': kind, 'offset': offset, 'limit': limit,
      }))
          .map((m) => Item.fromMap(m as Map))
          .toList();

  static Future<List<Item>> starred(String sort, bool asc, String kind, int offset, int limit) async =>
      (await call<List>('starred', {'sort': sort, 'asc': asc, 'kind': kind, 'offset': offset, 'limit': limit}))
          .map((m) => Item.fromMap(m as Map))
          .toList();

  static Future<String?> thumbnail(Item i) => call<String?>('thumbnail', {'space': i.space, 'path': i.path});
  static Future<void> open(Item i) => call('open', {'space': i.space, 'path': i.path});
  static Future<void> send(Item i) => call('send', {'space': i.space, 'path': i.path});
  static Future<void> setStar(Item i, bool on) => call('setStar', {'space': i.space, 'path': i.path, 'on': on});
  static Future<void> setOffline(Item i, bool on) => call('setOffline', {'space': i.space, 'path': i.path, 'on': on});
  static Future<void> rename(Item i, String name) => call('rename', {'space': i.space, 'path': i.path, 'name': name});
  static Future<void> delete(Item i) => call('delete', {'space': i.space, 'path': i.path});
  static Future<void> mkdir(int space, String dir, String name) => call('mkdir', {'space': space, 'dir': dir, 'name': name});
  static Future<int> pickUpload(int space, String dir) => call<int>('pickUpload', {'space': space, 'dir': dir});
  static Future<int> camera(int space, String dir) => call<int>('camera', {'space': space, 'dir': dir});
  static Future<bool> unlockVault(int space, String password) =>
      call<bool>('unlockVault', {'space': space, 'password': password});
  static Future<void> lockVaults() => call('lockVaults');
  static Future<int> sharedCount() => call<int>('sharedCount');
  static Future<int> uploadShared(int space, String dir) => call<int>('uploadShared', {'space': space, 'dir': dir});
  static Future<void> cancelShared() => call('cancelShared');
}

/// The pairing details in a QR code made by the desktop app ("Connect a phone…").
class Pairing {
  final String server, username, code, fingerprint;
  Pairing(this.server, this.username, this.code, this.fingerprint);

  static Pairing? parse(String s) {
    final u = Uri.tryParse(s);
    if (u == null || u.scheme != 'gocd' || u.host != 'pair') return null;
    final q = u.queryParameters;
    if ((q['s'] ?? '').isEmpty || (q['u'] ?? '').isEmpty || (q['c'] ?? '').isEmpty) return null;
    return Pairing(q['s']!, q['u']!, q['c']!, q['fp'] ?? '');
  }
}

String formatSize(int b) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  var v = b.toDouble();
  var i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return i == 0 ? '$b B' : '${v.toStringAsFixed(v < 10 ? 1 : 0)} ${units[i]}';
}

String formatDate(int ms) {
  final d = DateTime.fromMillisecondsSinceEpoch(ms);
  String two(int n) => n.toString().padLeft(2, '0');
  return '${two(d.day)}-${two(d.month)}-${d.year} ${two(d.hour)}:${two(d.minute)}';
}
