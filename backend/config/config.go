/*
Package config loads the backend's configuration from environment variables.

Every value is read once, at startup, by Load; the resulting Config is published
as C and read from there for the rest of the process lifetime, so no other
package needs to know an environment variable's name, default or format. A
required value that is missing or a value that cannot be parsed is an error, so
a misconfigured deployment fails at startup instead of silently falling back to
a default.
*/
package config

import (
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Defaults for the optional settings.
const (
	defaultFrontendOrigin           = "http://localhost:5173"
	defaultRedisAddr                = "redis:6379"
	defaultS3Endpoint               = "http://seaweed:8333"
	defaultS3Region                 = "sa-east-1"
	defaultS3Prefix                 = "runcodes"
	defaultJudgeAddr                = "judge:9000"
	defaultStaleTimeout             = 35 * time.Minute
	defaultMaxQueueDepth            = 100
	defaultSMTPPort                 = "587"
	defaultDeadlineReminderInterval = 30 * time.Minute
	// defaultOutputFileTTL matches the week the judge used to keep generated
	// archives: long enough to download after a deadline, short enough that a
	// term of runs does not stay forever.
	defaultOutputFileTTL = 7 * 24 * time.Hour
	// defaultOutputArchiveMaxBytes bounds the zip a submission's files are
	// downloaded in. The judge caps what one commit publishes; this backstop
	// covers runs made before that cap existed and a deployment that raised it.
	defaultOutputArchiveMaxBytes = 256 << 20
)

// Config holds every tunable of the backend service.
type Config struct {
	// HTTP server.
	Addr           string // RUNCODES_API_PORT
	Debug          bool   // DEBUG_MODE
	FrontendOrigin string // FRONTEND_ORIGIN

	// Authentication.
	JWTSecret string // RUNCODES_JWT_SECRET
	// LegacyPasswordSalt is the old system's global salt. It is only needed to
	// verify - and then upgrade - the passwords of users migrated from it.
	LegacyPasswordSalt string // RUNCODES_LEGACY_PASSWORD_SALT
	// PublicURL is the browser-facing origin of the SPA (for example
	// https://runcodes.example). Links in outgoing email point at it, so it is
	// not necessarily the URL this process is reached on.
	PublicURL string // RUNCODES_PUBLIC_URL

	DB    DBConfig
	Redis RedisConfig
	S3    S3Config
	Judge JudgeConfig
	Mail  MailConfig
	// Notifications configures the background deadline reminders.
	Notifications NotificationConfig
	// Limits holds the platform-wide limit defaults and the threshold that
	// alerts a professor when submissions start failing because of them.
	Limits LimitsConfig
	// OutputFiles controls how long the files a submission generated are kept.
	OutputFiles OutputFilesConfig
}

// OutputFilesConfig describes the retention of the files the judge publishes for
// download. They are not referenced by any row, so an expiry is the only thing
// that keeps the outputfiles bucket from growing with every run.
type OutputFilesConfig struct {
	// TTL is how long a generated file is kept after the judge uploaded it. 0
	// disables the sweep and leaves retention to the object store.
	TTL time.Duration
	// MaxArchiveBytes bounds the total size of the files served together as a
	// zip. The per-file downloads have no such cap; this one keeps a submission
	// that generated many large files from turning one request into an
	// unbounded stream.
	MaxArchiveBytes int64
}

// LimitsConfig is the platform's limit policy: the values a test case inherits
// when neither the exercise nor the case sets one, and the aggregation that
// warns the professor when a language is failing because of them.
type LimitsConfig struct {
	// Defaults apply to every language until the professor overrides them on the
	// exercise or on a test case.
	CPUTimeLimitSeconds int
	MemUsageLimitBytes  int64
	StackLimitBytes     int64
	FileSizeLimitBytes  int64

	// AlertThreshold is how many submissions in AlertWindow must fail because of
	// the same limit before the exercise owner hears about it; AlertCooldown
	// keeps one bad language from mailing once per submission.
	AlertThreshold int
	AlertWindow    time.Duration
	AlertCooldown  time.Duration
}

// NotificationConfig describes the background email reminders. The notifier
// runs inside the API process, so an interval that is a multiple of the window
// granularity is enough; there is no external scheduler to configure.
type NotificationConfig struct {
	// DeadlineReminders enables the "closing in a week / in three days" emails.
	DeadlineReminders bool
	// DeadlineReminderInterval is how often the notifier looks for exercises that
	// entered a reminder window.
	DeadlineReminderInterval time.Duration
}

// DBConfig describes the PostgreSQL connection.
type DBConfig struct {
	Host     string
	Port     string
	Name     string
	User     string
	Password string
	SSLMode  string
}

// DSN returns the lib/pq connection string.
func (d DBConfig) DSN() string {
	return fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		d.Host, d.Port, d.User, d.Password, d.Name, d.SSLMode,
	)
}

// RedisConfig describes the cache. The cache is optional: an address that does
// not answer degrades the cache to a no-op instead of failing requests.
type RedisConfig struct {
	Addr     string
	Password string
	DB       int
}

// S3Config describes the SeaweedFS (S3-compatible) endpoint.
type S3Config struct {
	Endpoint     string
	Region       string
	AccessKey    string
	SecretKey    string
	BucketPrefix string
}

// Bucket returns "<prefix>-<suffix>", the platform's bucket naming scheme.
func (s S3Config) Bucket(suffix string) string { return s.BucketPrefix + "-" + suffix }

// CommitsBucket holds the submitted source files.
func (s S3Config) CommitsBucket() string { return s.Bucket("commits") }

// CasesBucket holds test-case inputs, expected outputs and extra files.
func (s S3Config) CasesBucket() string { return s.Bucket("cases") }

// FilesBucket holds exercise compilation files and attachments.
func (s S3Config) FilesBucket() string { return s.Bucket("files") }

// OutputFilesBucket holds generated output archives.
func (s S3Config) OutputFilesBucket() string { return s.Bucket("outputfiles") }

// JudgeConfig describes how to reach the judge and how long a claimed commit
// may stay in flight before the reconciliation sweeper gives up on it.
type JudgeConfig struct {
	// Addr is the judge's gRPC target: "host:port" by default, or any target the
	// configured resolver understands ("dns:///judge:9000", say). The judge has
	// no HTTP application API; only its health probes are HTTP.
	Addr         string
	Token        string
	StaleTimeout time.Duration
	// MaxQueueDepth bounds the number of submissions waiting for a judge
	// worker. The backend refuses new submissions above it instead of letting
	// the durable queue grow without bound.
	MaxQueueDepth int
}

// MailConfig describes the SMTP submission endpoint used for account email.
// Username may be empty: a local catcher such as smtp4dev accepts mail without
// authentication.
type MailConfig struct {
	Host     string // RUNCODES_SMTP_HOST
	Port     string // RUNCODES_SMTP_PORT
	Username string // RUNCODES_SMTP_USERNAME
	Password string // RUNCODES_SMTP_PASSWORD
	From     string // RUNCODES_SMTP_FROM, e.g. "RunCodes <no-reply@example.com>"
}

// C is the process configuration, published by Load. The rest of the process
// treats it as read-only; the single exception is main enabling debug mode from
// the -debug flag before any consumer runs.
var C *Config

// Get returns the loaded configuration. It panics when called before Load,
// which would be a startup wiring mistake rather than a runtime condition.
func Get() *Config {
	if C == nil {
		panic("config: Get called before Load")
	}
	return C
}

// Load builds the configuration from the environment, applying defaults, and
// publishes it as C.
func Load() (*Config, error) {
	debug, err := envBool("DEBUG_MODE", false)
	if err != nil {
		return nil, err
	}

	redisDB, err := envInt("RUNCODES_REDIS_DB", 0)
	if err != nil {
		return nil, err
	}

	staleTimeout, err := envDuration("RUNCODES_JUDGE_STALE_TIMEOUT", defaultStaleTimeout)
	if err != nil {
		return nil, err
	}

	maxQueueDepth, err := envInt("RUNCODES_JUDGE_MAX_QUEUE_DEPTH", defaultMaxQueueDepth)
	if err != nil {
		return nil, err
	}

	defaultCPULimit, err := envInt("RUNCODES_DEFAULT_CPU_TIME_LIMIT_SECONDS", 5)
	if err != nil {
		return nil, err
	}
	defaultMemLimit, err := envInt("RUNCODES_DEFAULT_MEM_USAGE_LIMIT_BYTES", 512<<20)
	if err != nil {
		return nil, err
	}
	defaultStackLimit, err := envInt("RUNCODES_DEFAULT_STACK_LIMIT_BYTES", 0)
	if err != nil {
		return nil, err
	}
	defaultFileSizeLimit, err := envInt("RUNCODES_DEFAULT_FILE_SIZE_LIMIT_BYTES", 256<<20)
	if err != nil {
		return nil, err
	}
	limitAlertThreshold, err := envInt("RUNCODES_LIMIT_ALERT_THRESHOLD", 5)
	if err != nil {
		return nil, err
	}
	limitAlertWindow, err := envDuration("RUNCODES_LIMIT_ALERT_WINDOW", time.Hour)
	if err != nil {
		return nil, err
	}
	limitAlertCooldown, err := envDuration("RUNCODES_LIMIT_ALERT_COOLDOWN", 6*time.Hour)
	if err != nil {
		return nil, err
	}
	if defaultCPULimit <= 0 {
		return nil, fmt.Errorf("RUNCODES_DEFAULT_CPU_TIME_LIMIT_SECONDS must be positive")
	}
	if defaultMemLimit < 0 || defaultStackLimit < 0 || defaultFileSizeLimit < 0 {
		return nil, fmt.Errorf("the default byte limits cannot be negative")
	}
	if limitAlertThreshold < 1 {
		return nil, fmt.Errorf("RUNCODES_LIMIT_ALERT_THRESHOLD must be at least 1")
	}

	outputFileTTL, err := envDuration("RUNCODES_OUTPUT_FILE_TTL", defaultOutputFileTTL)
	if err != nil {
		return nil, err
	}
	if outputFileTTL < 0 {
		return nil, fmt.Errorf("RUNCODES_OUTPUT_FILE_TTL cannot be negative")
	}
	outputArchiveMaxBytes, err := envInt(
		"RUNCODES_OUTPUT_ARCHIVE_MAX_BYTES", defaultOutputArchiveMaxBytes,
	)
	if err != nil {
		return nil, err
	}
	if outputArchiveMaxBytes <= 0 {
		return nil, fmt.Errorf("RUNCODES_OUTPUT_ARCHIVE_MAX_BYTES must be positive")
	}

	deadlineReminders, err := envBool("RUNCODES_DEADLINE_REMINDERS", true)
	if err != nil {
		return nil, err
	}
	deadlineReminderInterval, err := envDuration(
		"RUNCODES_DEADLINE_REMINDER_INTERVAL", defaultDeadlineReminderInterval,
	)
	if err != nil {
		return nil, err
	}
	if deadlineReminderInterval < time.Minute {
		return nil, fmt.Errorf(
			"RUNCODES_DEADLINE_REMINDER_INTERVAL must be at least one minute",
		)
	}

	// A prefix of only dashes trims down to nothing, which would leave the
	// buckets named "-commits" and so on.
	prefix := strings.Trim(env("RUNCODES_S3_BUCKET_PREFIX", defaultS3Prefix), "-")
	if prefix == "" {
		prefix = defaultS3Prefix
	}

	cfg := &Config{
		Addr:           os.Getenv("RUNCODES_API_PORT"),
		Debug:          debug,
		FrontendOrigin: env("FRONTEND_ORIGIN", defaultFrontendOrigin),

		JWTSecret:          os.Getenv("RUNCODES_JWT_SECRET"),
		LegacyPasswordSalt: os.Getenv("RUNCODES_LEGACY_PASSWORD_SALT"),
		PublicURL:          strings.TrimRight(os.Getenv("RUNCODES_PUBLIC_URL"), "/"),

		DB: DBConfig{
			Host:     os.Getenv("RUNCODES_DB_HOST"),
			Port:     os.Getenv("RUNCODES_DB_PORT"),
			Name:     os.Getenv("RUNCODES_DB_NAME"),
			User:     os.Getenv("RUNCODES_DB_USER"),
			Password: os.Getenv("RUNCODES_DB_PASSWORD"),
			SSLMode:  env("RUNCODES_DB_SSLMODE", "disable"),
		},
		Redis: RedisConfig{
			Addr:     env("RUNCODES_REDIS_ADDR", defaultRedisAddr),
			Password: os.Getenv("RUNCODES_REDIS_PASSWORD"),
			DB:       redisDB,
		},
		S3: S3Config{
			Endpoint:     env("RUNCODES_S3_ENDPOINT", defaultS3Endpoint),
			Region:       env("RUNCODES_S3_REGION", defaultS3Region),
			AccessKey:    os.Getenv("RUNCODES_S3_CREDENTIALS_KEY"),
			SecretKey:    os.Getenv("RUNCODES_S3_CREDENTIALS_SECRET"),
			BucketPrefix: prefix,
		},
		Judge: JudgeConfig{
			Addr:          judgeAddr(),
			Token:         os.Getenv("RUNCODES_JUDGE_TOKEN"),
			StaleTimeout:  staleTimeout,
			MaxQueueDepth: maxQueueDepth,
		},
		Mail: MailConfig{
			Host:     os.Getenv("RUNCODES_SMTP_HOST"),
			Port:     env("RUNCODES_SMTP_PORT", defaultSMTPPort),
			Username: os.Getenv("RUNCODES_SMTP_USERNAME"),
			Password: os.Getenv("RUNCODES_SMTP_PASSWORD"),
			From:     os.Getenv("RUNCODES_SMTP_FROM"),
		},
		Notifications: NotificationConfig{
			DeadlineReminders:        deadlineReminders,
			DeadlineReminderInterval: deadlineReminderInterval,
		},
		OutputFiles: OutputFilesConfig{
			TTL:             outputFileTTL,
			MaxArchiveBytes: int64(outputArchiveMaxBytes),
		},
		Limits: LimitsConfig{
			CPUTimeLimitSeconds: defaultCPULimit,
			MemUsageLimitBytes:  int64(defaultMemLimit),
			StackLimitBytes:     int64(defaultStackLimit),
			FileSizeLimitBytes:  int64(defaultFileSizeLimit),
			AlertThreshold:      limitAlertThreshold,
			AlertWindow:         limitAlertWindow,
			AlertCooldown:       limitAlertCooldown,
		},
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	C = cfg

	return cfg, nil
}

func (c *Config) validate() error {
	required := []struct {
		name  string
		value string
	}{
		{"RUNCODES_API_PORT", c.Addr},
		{"RUNCODES_JWT_SECRET", c.JWTSecret},
		{"RUNCODES_DB_HOST", c.DB.Host},
		{"RUNCODES_DB_PORT", c.DB.Port},
		{"RUNCODES_DB_USER", c.DB.User},
		{"RUNCODES_DB_PASSWORD", c.DB.Password},
		{"RUNCODES_DB_NAME", c.DB.Name},
		{"RUNCODES_PUBLIC_URL", c.PublicURL},
		{"RUNCODES_SMTP_HOST", c.Mail.Host},
		{"RUNCODES_SMTP_FROM", c.Mail.From},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s environment variable is not set", field.name)
		}
	}

	if err := checkPort("RUNCODES_API_PORT", c.Addr); err != nil {
		return err
	}
	if err := checkPort("RUNCODES_DB_PORT", c.DB.Port); err != nil {
		return err
	}
	if err := checkPort("RUNCODES_SMTP_PORT", c.Mail.Port); err != nil {
		return err
	}

	// The verification links are built as PublicURL + "/verify-email?token=...",
	// so an origin with a path, query or fragment would silently produce a broken
	// link in every message.
	publicURL, err := url.Parse(c.PublicURL)
	if err != nil || (publicURL.Scheme != "http" && publicURL.Scheme != "https") ||
		publicURL.Host == "" ||
		(publicURL.Path != "" && publicURL.Path != "/") ||
		publicURL.RawQuery != "" || publicURL.Fragment != "" {
		return fmt.Errorf(
			"RUNCODES_PUBLIC_URL must be an absolute http(s) origin without a path, got %q",
			c.PublicURL,
		)
	}

	// The From header is built from this value, so reject a malformed address
	// here rather than failing every signup after the account was created.
	if _, err := mail.ParseAddress(c.Mail.From); err != nil {
		return fmt.Errorf(
			"RUNCODES_SMTP_FROM must be a valid email address, got %q: %w",
			c.Mail.From, err,
		)
	}

	// An empty target fails every judge RPC only once a submission is
	// registered; catching it here points at the configuration instead.
	if strings.TrimSpace(c.Judge.Addr) == "" {
		return fmt.Errorf("RUNCODES_JUDGE_ADDR must not be empty")
	}

	if c.Judge.StaleTimeout <= 0 {
		return fmt.Errorf(
			"RUNCODES_JUDGE_STALE_TIMEOUT must be positive, got %s", c.Judge.StaleTimeout,
		)
	}

	if c.Judge.MaxQueueDepth <= 0 {
		return fmt.Errorf(
			"RUNCODES_JUDGE_MAX_QUEUE_DEPTH must be positive, got %d",
			c.Judge.MaxQueueDepth,
		)
	}

	if c.Redis.DB < 0 {
		return fmt.Errorf("RUNCODES_REDIS_DB must not be negative, got %d", c.Redis.DB)
	}

	// The frontend is served same-origin through the proxy, so CORS only matters
	// for a separate origin (a local `bun run dev`, say). The default is the
	// development origin, so a real cross-origin deployment that forgets to set
	// FRONTEND_ORIGIN is still rejected rather than silently allowed.
	if c.FrontendOrigin == "*" {
		return fmt.Errorf("FRONTEND_ORIGIN must be a single origin, not a wildcard")
	}
	if _, err := url.Parse(c.FrontendOrigin); err != nil {
		return fmt.Errorf("FRONTEND_ORIGIN must be a valid origin, got %q", c.FrontendOrigin)
	}

	return nil
}

/*
LogInsecureTransportWarnings names the variables to set when the process talks to
its dependencies in clear text. It is kept out of validate so the messages are
emitted through the configured logger, and so a plaintext internal network is not
mistaken for a startup error.
*/
func (c *Config) LogInsecureTransportWarnings() {
	if c.DB.SSLMode == "disable" {
		slog.Warn("database connections are not encrypted",
			"variable", "RUNCODES_DB_SSLMODE",
		)
	}

	// The deprecated RUNCODES_JUDGE_URL is accepted as a gRPC target, but the
	// transport is plaintext: never let an https:// value imply otherwise.
	if os.Getenv("RUNCODES_JUDGE_ADDR") == "" {
		legacy := strings.TrimSpace(os.Getenv("RUNCODES_JUDGE_URL"))
		if strings.HasPrefix(strings.ToLower(legacy), "https://") {
			slog.Warn("RUNCODES_JUDGE_URL uses https://, but the judge speaks plaintext gRPC; the scheme is stripped and the connection is not encrypted",
				"variable", "RUNCODES_JUDGE_URL",
			)
		}
	}
}

// checkPort validates that a value is a usable TCP port number.
func checkPort(name, value string) error {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf(
			"%s must be a port number between 1 and 65535, got %q", name, value,
		)
	}

	return nil
}

/*
judgeAddr resolves the judge's gRPC target.

RUNCODES_JUDGE_ADDR is the documented variable. RUNCODES_JUDGE_URL is still
accepted for deployments that have not renamed it yet; its http(s) scheme is
stripped, because a gRPC target is "host:port", not a URL. A trailing slash is
removed so an accidental path separator does not become part of the target.
*/
func judgeAddr() string {
	raw := env("RUNCODES_JUDGE_ADDR", os.Getenv("RUNCODES_JUDGE_URL"))
	if raw == "" {
		raw = defaultJudgeAddr
	}

	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "http://")
	raw = strings.TrimPrefix(raw, "https://")

	return strings.TrimRight(raw, "/")
}

// env returns the value of the environment variable named by the key, or def
// when it is unset or empty.
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return def
}

// envInt returns the parsed int value of the environment variable named by the
// key, or def when it is unset or empty.
func envInt(key string, def int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return def, nil
	}

	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer, got %q", key, raw)
	}

	return n, nil
}

// envBool returns the parsed bool value of the environment variable named by
// the key, or def when it is unset or empty.
func envBool(key string, def bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return def, nil
	}

	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean, got %q", key, raw)
	}

	return b, nil
}

// envDuration returns the parsed duration value of the environment variable
// named by the key, or def when it is unset or empty. Only the Go duration
// syntax is accepted: a bare number has no obvious unit, and reading "15" as
// fifteen seconds where fifteen minutes were meant would silently break the
// feature it configures.
func envDuration(key string, def time.Duration) (time.Duration, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return def, nil
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf(
			"%s must be a duration such as 15m, got %q", key, raw,
		)
	}

	return d, nil
}
