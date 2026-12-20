# Testing Go-CloudDrive

## Automated tests

```sh
go vet ./...
go test ./... -count=1
```

The server and end-to-end tests need MySQL (see *Development* in
[README.md](README.md)); they create and drop their own `DB_TEST_NAME*`
databases and never touch `DB_NAME`.

| Feature | Test | What it proves |
|---|---|---|
| Basic sync | `TestTwoClientsSync` | bulk copy, edits, renames, deletes and conflicts between two clients |
| Version history, trash | `TestVersionsAndTrash` | restore an earlier version and a deleted file; expired versions free their storage, live files keep theirs |
| Recovery key | `TestRecoveryKey`, `TestSealOpen` | sign in without the passphrase; a new key replaces the old one |
| Passphrase change | `TestChangePassphraseReencrypt` | other devices need the new passphrase; files are re-encrypted |
| Database backup | `TestBackupRestore` | a dump loads into an empty database with the same rows |
| Cloud backup | `TestS3Backup`, `TestS3LargeFile` | snapshots share files; what no snapshot needs is deleted, with its hidden versions; damaged files are reported; a failed backup loses nothing; the limit holds; a snapshot restores |
| Backups page | `TestBackupsPage` | settings are tested before they are saved; the secret key is never shown |
| Resumable uploads | `TestResumableUpload`, `TestResumableUploadClient` | wrong offsets, early commits, conflicts and bad hashes are refused; an upload survives cut connections |
| Ignore rules | `TestRules`, `TestIgnoreFile` | pattern matching; ignored files stay local until the rule is removed |
| Bandwidth limits | `TestRateLimit` | the rate is kept; no limit means no delay |
| Selective sync | `TestSelectiveSync` | excluding a folder deletes nothing on the server and keeps unsynced edits; including it restores it |
| Shared folders | `TestSharing` | invites, roles, private files stay private, a locally deleted shared folder is fetched again, removed members, deleting a share |
| Vaults | `TestVault`, `TestVaultKey`, `TestVaultNames` | locking removes only local files and keeps changes that cannot upload; the server, log and history never see names; sharing, new password, recovery key, sign-out, delete forever |
| Vaults in Explorer | `TestExplorerStatus`, `TestVaultShortcut` | a vault in a registered sync folder locks cleanly; the shortcut opens the right vault |
| Missing sync folder | `TestMissingSyncFolder` | a sync folder that is gone at start deletes nothing on the server |
| Stopping the watcher | `TestWatcherClose` | stopping never waits for the next file change (Windows) |
| Windows of the client | `TestRenderWindows` | every window renders (`GOCD_RENDER_DIR=DIR` saves screenshots) |

## Manual test plans

Use a test server and test accounts, not your real files. You need:

- user **alice** signed in on two computers, **A1** and **A2**;
- user **bob** signed in on a third, **B**;
- some small files and one file larger than 100 MB.

On one computer, separate `--config-dir` and sync folders also work.

### 1. Version history

1. On A1 create `doc.txt` with the text "one". Wait for the green tick, change
   it to "two", and wait again.
2. Tray menu → **Restore files…** → **Earlier versions** → **Choose file…** →
   `doc.txt`. *Expect:* one version, with the time and the name of the device.
3. Press **Restore**. *Expect:* `doc.txt` says "one" on A1 and A2, and the list
   now also has the version that said "two".
4. Choose a file outside the sync folder. *Expect:* a message, no list.

### 2. Trash

1. On A1 delete a folder with a few files. *Expect:* it goes from A2 too.
2. **Restore files…** → **Deleted files**, and search for part of a name.
   *Expect:* only matching files.
3. Restore one. *Expect:* it is back on A1 and A2 in its old folder, and no
   longer in the list.
4. On the server set `VERSION_RETENTION_DAYS=0` and restart it. *Expect:*
   within a minute the list is empty, and live files still open. Set it back.

### 3. Recovery key

1. Sign in as a new user. *Expect:* the recovery key is shown once; **Copy**
   works. The admin **Users** page shows "recovery key".
2. On another computer sign in as that user and enter the recovery key where
   the passphrase is asked. *Expect:* the sign-in works, and a window asks for
   a new passphrase, then shows a new recovery key.
3. Sign in once more with the *old* recovery key. *Expect:* refused.
4. With an account made before this feature: *expect* an offer to create a
   recovery key shortly after the client starts.

### 4. Database backups

1. Admin → **Backups** → **Database backups on this server** → **Back up now**. *Expect:* a new file in the list and
   in `BACKUP_DIR`. Download it.
2. Load it into an **empty** database:
   `gunzip -c gocd-db-….sql.gz | mysql -h HOST -u USER -p EMPTY_DB`.
   *Expect:* no errors, and the same number of rows in `users` and `files`.
3. Make more backups than `BACKUP_KEEP`. *Expect:* the oldest ones go.

### 5. Resumable uploads

1. In **Settings** set the upload limit to 2000 KB/s and copy the large file
   into the sync folder.
2. Halfway, turn the network off for 20 seconds and on again. *Expect:* the
   upload goes on and finishes without starting again: the bytes sent in
   **Performance** are about the size of the file, not more.
3. Restart the server halfway through another upload. *Expect:* it finishes.
4. Compare checksums on A1 and A2. *Expect:* equal.

### 6. Ignore rules

1. Create `.gocdignore` at the top of the sync folder with the lines `*.log`
   and `/build`.
2. Create `a.log`, `build/x`, `src/build/y` and `z.tmp`. *Expect:* only
   `src/build/y` reaches A2.
3. Remove the `*.log` line. *Expect:* `a.log` reaches A2.
4. Add a rule for a file that is already synced. *Expect:* the file stays
   everywhere, and further edits are not synced.

### 7. Bandwidth limits

1. Set the upload limit to 500 KB/s, press **Save**, and copy in several large
   files. *Expect:* **Performance** shows about 500 KB/s in total.
2. Clear the limit while they upload. *Expect:* the speed rises at once.
3. Do the same for downloads on A2.
4. Enter `abc`. *Expect:* a message, nothing saved.

### 8. Selective sync

1. On A2 stop syncing and edit a file in the folder `Photos`.
2. **Settings** → **Choose folders…**, untick `Photos`, **Save**. *Expect:* its
   other files go from A2, the edited one stays, and A1 still has everything.
3. Add a file to `Photos` on A1. *Expect:* it does not arrive on A2.
4. Tick `Photos` again and start syncing. *Expect:* everything comes back, and
   the edited file is kept as a conflict copy.

### 9. Shared folders

1. On A1: **Shared folders…**, create "Team", invite `bob` with *can edit*.
   *Expect:* `Shared/Team` appears on A1, A2 and B within seconds.
2. Add and edit files on A1 and B. *Expect:* they sync both ways.
3. Invite a name that does not exist. *Expect:* "there is no user".
4. Invite `bob` again with *can view*. *Expect:* changes on B no longer upload;
   changes on A1 still arrive.
5. Delete the whole `Shared/Team` folder on B in one go (Explorer). *Expect:*
   it comes back, and nothing is deleted on A1.
6. Give B a personal folder `Shared/Plans`, then have alice share a folder
   called "Plans". *Expect:* B gets it as `Plans (number)`, and bob's own files
   do not appear on A1.
7. **Remove** bob. *Expect:* on B the folder moves to
   `<sync folder> - no longer shared`. Check this on Windows in particular,
   where the sync folder is registered with Explorer.
8. Delete the share on A1 while it has files. *Expect:* refused. Empty it and
   try again. *Expect:* it is gone.

### 10. Vaults

1. On A1: **Vaults…**, create "Private". *Expect:* it is listed as locked, and
   on Windows `Vaults\Private (locked)` appears in the sync folder.
2. Double-click that shortcut. *Expect:* a password window in front. Enter a
   wrong password (*expect* a message), then the right one. *Expect:* the folder
   opens and the shortcut is gone.
3. Put files in it, wait for the green ticks, and press **Lock**. *Expect:* the
   folder goes and the shortcut is back; on A2 nothing was visible at any time.
4. Unlock on A2. *Expect:* the same files.
5. Open a file of the vault in Word, then lock. *Expect:* a message that a file
   remains. Close Word, unlock and lock. *Expect:* nothing remains.
6. Unlock, then press Win+L and sign back in after 20 seconds. *Expect:* locked.
   Do the same with **Lock vaults after** at 5 minutes, leaving the computer.
7. Unlock, then quit the client from the tray. *Expect:* no files in `Vaults`.
   Repeat, but end the process in Task Manager. *Expect:* the files go when the
   client starts again.
8. With the client not running, double-click the shortcut. *Expect:* it starts
   and asks for the password.
9. **Share…** with `bob`. *Expect:* B lists the vault and needs the password.
10. Unlock with the recovery key. *Expect:* it opens and offers a new password.
11. Delete a file in the vault, then **Restore files…** → **Deleted files** →
    **Delete forever**. *Expect:* it is gone from the list.

### 11. Cloud backup

The automated tests use a stand-in for the storage. To run one against a real
bucket: `GOCD_TEST_S3="https://s3.REGION.backblazeb2.com BUCKET KEY_ID SECRET"
go test ./internal/server -run TestS3LargeFile`.

1. Set up a Backblaze bucket as the [README](README.md#backups) says. First
   enter a wrong application key. *Expect:* "Not saved", with the reason.
2. Enter the right one. *Expect:* "the bucket works", and within a minute the
   backup runs and then shows one snapshot.
3. Press **Back up now**. *Expect:* a second snapshot within seconds, with
   little uploaded.
4. Set **Storage limit** below what is stored and back up. *Expect:* it fails
   and says so. Set it back.
5. Keep 1 snapshot and back up. *Expect:* the bucket on Backblaze, with hidden
   files shown, has one folder below `snapshots/`.
6. Restore to an empty test server as the README says, and sign in with a
   client. *Expect:* all files arrive and open.

### Upgrading

1. Back up the database, then upgrade the server only. *Expect:* migration
   `0006` runs, and clients of the previous version keep syncing.
2. Let the clients update. *Expect:* nothing is downloaded or uploaded again.
