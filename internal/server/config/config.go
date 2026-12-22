// Package config loads the server configuration from the environment,
// reading a .env file first if one exists.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
)

type Config struct {
	DBHost, DBPort, DBUser, DBPassword, DBName string

	AdminUser, AdminPassword string

	ListenAddr string
	PublicURL  string
	TLSCert    string
	TLSKey     string

	DefaultVolumePath   string
	MaxTransfersPerUser int

	ClientsDir string // client installers served at /downloads/

	VersionRetentionDays int    // how long earlier versions and deleted files are kept
	BackupDir            string // daily database backups ("" = off)
	BackupKeep           int    // how many backups to keep
}

// Load reads envFile (ignored if missing) and then the process environment.
// Real environment variables win over the file.
func Load(envFile string) (*Config, error) {
	if envFile != "" {
		if err := godotenv.Load(envFile); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read %s: %w", envFile, err)
		}
	}
	c := &Config{
		DBHost:            get("DB_HOST", "127.0.0.1"),
		DBPort:            get("DB_PORT", "3306"),
		DBUser:            get("DB_USER", ""),
		DBPassword:        get("DB_PASSWORD", ""),
		DBName:            get("DB_NAME", "gocd"),
		AdminUser:         get("ADMIN_USER", "admin"),
		AdminPassword:     get("ADMIN_PASSWORD", ""),
		ListenAddr:        get("LISTEN_ADDR", ":8443"),
		PublicURL:         get("PUBLIC_URL", ""),
		TLSCert:           get("TLS_CERT", ""),
		TLSKey:            get("TLS_KEY", ""),
		DefaultVolumePath: get("DEFAULT_VOLUME_PATH", "./data"),
		ClientsDir:        get("CLIENTS_DIR", "dist/clients"),
	}
	if _, err := strconv.Atoi(c.ListenAddr); err == nil {
		c.ListenAddr = ":" + c.ListenAddr // a bare port such as 8443
	}
	c.BackupDir = get("BACKUP_DIR", filepath.Join(c.DefaultVolumePath, "backups"))
	for _, n := range []struct {
		key      string
		dst      *int
		def, min int
	}{
		{"MAX_TRANSFERS_PER_USER", &c.MaxTransfersPerUser, 8, 1},
		{"VERSION_RETENTION_DAYS", &c.VersionRetentionDays, 30, 0},
		{"BACKUP_KEEP", &c.BackupKeep, 7, 1},
	} {
		*n.dst = n.def
		if v := os.Getenv(n.key); v != "" {
			i, err := strconv.Atoi(v)
			if err != nil || i < n.min {
				return nil, fmt.Errorf("%s: invalid value %q", n.key, v)
			}
			*n.dst = i
		}
	}
	if c.DBUser == "" {
		return nil, fmt.Errorf("DB_USER is not set (see .env.example)")
	}
	return c, nil
}

// DSN returns the MySQL data source name for database name db.
func (c *Config) DSN(db string) string {
	m := mysql.NewConfig()
	m.User, m.Passwd = c.DBUser, c.DBPassword
	m.Net, m.Addr, m.DBName = "tcp", net.JoinHostPort(c.DBHost, c.DBPort), db
	m.ParseTime, m.Loc, m.MultiStatements = true, time.UTC, true
	m.Collation = "utf8mb4_bin"
	return m.FormatDSN()
}

func get(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}
