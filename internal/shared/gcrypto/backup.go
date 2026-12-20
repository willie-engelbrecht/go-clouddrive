package gcrypto

import "strings"

// Backups that the server sends to cloud storage are encrypted once more,
// with a backup key of the server administrator's. It has the form of a
// recovery key: random, so it needs no slow derivation.

// NewBackupKey returns a new backup key, e.g. "ABCD-EFGH-...".
func NewBackupKey() string { return NewRecoveryKey() }

// NormalizeBackupKey returns the grouped form of something typed as a backup
// key, and whether it has the shape of one.
func NormalizeBackupKey(s string) (string, bool) {
	s, ok := NormalizeRecoveryKey(s)
	if !ok {
		return "", false
	}
	var groups []string
	for i := 0; i < len(s); i += 4 {
		groups = append(groups, s[i:i+4])
	}
	return strings.Join(groups, "-"), true
}

// BackupCipherKey derives the AES key that encrypts backups from a
// (normalized) backup key.
func BackupCipherKey(backupKey string) []byte {
	return derive([]byte(strings.ReplaceAll(backupKey, "-", "")), "gocd-backup-v1")
}
