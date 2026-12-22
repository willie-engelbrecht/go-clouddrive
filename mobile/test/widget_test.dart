import 'package:clouddrive/drive.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  test('parses the desktop app\'s pairing QR code', () {
    final p = Pairing.parse('gocd://pair?c=gcp_ab-c&fp=ab12&s=https%3A%2F%2Fcloud.example.com%3A8443&u=willie+b');
    expect(p, isNotNull);
    expect(p!.server, 'https://cloud.example.com:8443');
    expect(p.username, 'willie b');
    expect(p.code, 'gcp_ab-c');
    expect(p.fingerprint, 'ab12');
    expect(Pairing.parse('https://example.com'), isNull);
    expect(Pairing.parse('gocd://pair?s=x&u=y'), isNull);
  });

  test('formats sizes', () {
    expect(formatSize(512), '512 B');
    expect(formatSize(1536), '1.5 KB');
    expect(formatSize(50 << 20), '50 MB');
  });
}
