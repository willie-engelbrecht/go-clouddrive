# Cloud Drive for Android

The Android app for Go-CloudDrive (Flutter UI, Kotlin core). What it does
and how to connect it is in the main [README](../README.md#android-app).

## Layout

- `lib/` – the Flutter UI. It never talks to the server or holds keys.
- `android/app/src/main/kotlin/.../core/` – everything else: crypto (a port of
  `internal/shared/gcrypto`), the API client, key storage (Android Keystore),
  the file list (SQLite), uploads, offline copies, previews, background jobs
  (WorkManager) and the Files picker (`DriveProvider`, a DocumentsProvider).
- `MainActivity.kt` connects the two over the method channel `gocd/drive` and
  the event channel `gocd/events`, and handles the share sheet, the camera and
  opening files in other apps.

## Build and install

You need Flutter, the Android SDK and **JDK 21** (newer JDKs break the
Android build's `jlink` step).

```sh
cd mobile
export JAVA_HOME=/path/to/jdk21
flutter build apk --debug        # build/app/outputs/flutter-apk/app-debug.apk
flutter install                  # or: adb install -r build/app/outputs/flutter-apk/app-debug.apk
```

`android/gradle.properties` turns off incremental Kotlin builds because they
fail when the project and the pub cache are on different drives (Windows).

### Release build

A release build is smaller and faster, and is signed with your own key.
Make the key once and keep it safe: Android installs an update only if it is
signed with the same key.

```sh
keytool -genkeypair -keystore ~/clouddrive-release.jks -storetype PKCS12 \
  -alias clouddrive -keyalg RSA -keysize 4096 -validity 10000 -dname "CN=Cloud Drive"
```

Then create `android/key.properties` (git ignores it):

```properties
storeFile=/home/you/clouddrive-release.jks
storePassword=...
keyAlias=clouddrive
keyPassword=...
```

```sh
./build.sh                       # build/app/outputs/flutter-apk/app-release.apk
adb install -r build/app/outputs/flutter-apk/app-release.apk
```

`build.sh` versions the app like the desktop client, `dd-mm-yy.nn` (the date and
the build of that day; Settings → About shows it), with the version code
`yymmddnn`. Set `GOCD_VERSION` to build a given version.

Without `key.properties` the release build is signed with the debug key. A
phone with the debug build must uninstall it before installing a release
build (and the other way round), because the keys differ; it then needs
signing in again. Release builds are shrunk by R8;
`android/app/proguard-rules.pro` keeps what is created by reflection.

`dart run flutter_launcher_icons` regenerates the launcher icons from
`assets/icon.png` and `assets/icon_foreground.png`.

## Testing

`gradlew` is not in git; the first `flutter build apk` creates it.

```sh
flutter test                                       # Dart unit tests
cd android && ./gradlew :app:testDebugUnitTest      # Kotlin crypto against the Go vectors
```

`CryptoTest` decrypts the files in `android/app/src/test/resources/vectors/`,
which Go writes, and writes `kotlin.json` there for Go to check:

```sh
GOCD_WRITE_VECTORS=1 go test ./internal/shared/gcrypto -run TestWriteVectors   # regenerate the vectors
go test ./internal/shared/gcrypto -run TestKotlinVectors                       # after CryptoTest ran
```

### On a phone, against a test server

`TestMobileHarness` (in `internal/client/e2e_mobile_test.go`) starts a test
server on `https://127.0.0.1:8443` with its own database
(`DB_TEST_NAME` + `_mobile`) and two desktop clients:

- **test**, with passphrase `phone pass 123`, photos, documents, 300 files in
  `Many/`, a 12 MiB file and a vault `Secret` (password `vaultpass1`);
- **e2etest**, who shares the folder `Team` with test as an editor.

It runs until you stop it and writes the details to `$GOCD_MOBILE_DIR/info.txt`
(server URL, token, certificate pin, recovery key, and the desktop sync
folders, so you can check what the phone uploads).

```sh
export GOCD_MOBILE_DIR=/some/empty/dir GOCD_TEST_ENV=path/to/test.env
go test ./internal/client -run TestMobileHarness -count=1 -timeout 0 -v &
adb reverse tcp:8443 tcp:8443          # the phone reaches it as https://localhost:8443
touch $GOCD_MOBILE_DIR/pair            # writes pairing.txt with a one-time pairing code
touch $GOCD_MOBILE_DIR/stop            # stops the harness
```

`DriveTest` runs on the phone and checks the core end to end: sign-in with a
pairing code and a token, the passphrase, listing, paging, sorting and
filters, downloads, previews, uploads (also resumable ones, name clashes and a refused one that must not hold up the rest),
folders, stars, rename, delete, the shared folder, vaults (password, recovery
key, locking), the Files picker (read and write) and offline copies (which
must stay encrypted). Take the values from `info.txt`; spaces in the
passphrase are written as `_`; `code` (from `pairing.txt`) is optional:

```sh
cd android
P=-Pandroid.testInstrumentationRunnerArguments
./gradlew :app:connectedDebugAndroidTest "$P.url=https://localhost:8443" \
  "$P.token=TOKEN" "$P.pin=PIN" "$P.passphrase=phone_pass_123" \
  "$P.recovery=RECOVERY_KEY" "$P.code=PAIRING_CODE"
```

It signs the app in as test, so sign in again afterwards (or reinstall).
