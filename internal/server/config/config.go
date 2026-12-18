// Package config loads the server configuration from the environment,
// reading a .env file first if one exists.
package config

import (
	"fmt"
	"net"
	"os"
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
		DBHost:              get("DB_HOST", "127.0.0.1"),
		DBPort:              get("DB_PORT", "3306"),
		DBUser:              get("DB_USER", ""),
		DBPassword:          get("DB_PASSWORD", ""),
		DBName:              get("DB_NAME", "gocd"),
		AdminUser:           get("ADMIN_USER", "admin"),
		AdminPassword:       get("ADMIN_PASSWORD", ""),
		ListenAddr:          get("LISTEN_ADDR", ":8443"),
		PublicURL:           get("PUBLIC_URL", ""),
		TLSCert:             get("TLS_CERT", ""),
		TLSKey:              get("TLS_KEY", ""),
		DefaultVolumePath:   get("DEFAULT_VOLUME_PATH", "./data/vol1"),
		MaxTransfersPerUser: 8,
		ClientsDir:          get("CLIENTS_DIR", "dist/clients"),
	}
	if v := os.Getenv("MAX_TRANSFERS_PER_USER"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("MAX_TRANSFERS_PER_USER: invalid value %q", v)
		}
		c.MaxTransfersPerUser = n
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
