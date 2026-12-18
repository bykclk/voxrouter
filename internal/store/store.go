// Package store keeps the request log in SQLite. The log is the source of
// truth for usage reports and, after a restart, for quota state.
package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/bykclk/voxrouter/internal/router"
)

type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS requests (
	id            TEXT PRIMARY KEY,
	at            INTEGER NOT NULL, -- unix ms
	project       TEXT NOT NULL,
	strategy      TEXT NOT NULL,
	ok            INTEGER NOT NULL,
	status        INTEGER NOT NULL,
	error_code    TEXT NOT NULL DEFAULT '',
	error         TEXT NOT NULL DEFAULT '',
	provider      TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	language      TEXT NOT NULL DEFAULT '',
	bytes         INTEGER NOT NULL,
	audio_seconds REAL NOT NULL,
	cost_usd      REAL NOT NULL,
	latency_ms    INTEGER NOT NULL,
	attempts      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS requests_at ON requests(at);
CREATE INDEX IF NOT EXISTS requests_project_at ON requests(project, at);

CREATE TABLE IF NOT EXISTS attempts (
	request_id    TEXT NOT NULL REFERENCES requests(id),
	seq           INTEGER NOT NULL,
	at            INTEGER NOT NULL,
	provider      TEXT NOT NULL,
	model         TEXT NOT NULL,
	ok            INTEGER NOT NULL,
	latency_ms    INTEGER NOT NULL,
	audio_seconds REAL NOT NULL,
	cost_usd      REAL NOT NULL,
	error_kind    TEXT NOT NULL DEFAULT '',
	error         TEXT NOT NULL DEFAULT '',
	status        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (request_id, seq)
);
CREATE INDEX IF NOT EXISTS attempts_provider_at ON attempts(provider, at);
`

// Open opens (creating if needed) the database at path; ":memory:" for tests.
func Open(path string) (*Store, error) {
	dsn := ":memory:"
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		dsn = "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection: serializes writes (SQLite allows one writer anyway)
	// and keeps an in-memory database alive and shared.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Record implements router.Recorder.
func (s *Store) Record(ctx context.Context, r *router.Record) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO requests
		(id, at, project, strategy, ok, status, error_code, error, provider, model, language, bytes, audio_seconds, cost_usd, latency_ms, attempts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.At.UnixMilli(), r.Project, string(r.Strategy), r.OK, r.Status, r.ErrorCode, r.Error,
		r.Provider, r.Model, r.Language, r.Bytes, r.AudioSeconds, r.CostUSD, r.Latency.Milliseconds(), len(r.Attempts),
	); err != nil {
		return err
	}
	for i, a := range r.Attempts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO attempts
			(request_id, seq, at, provider, model, ok, latency_ms, audio_seconds, cost_usd, error_kind, error, status)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, i, a.At.UnixMilli(), a.Provider, a.Model, a.OK, a.LatencyMS, a.AudioSeconds, a.CostUSD,
			string(a.ErrorKind), a.Error, a.Status,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// QuotaHistory rebuilds per-provider quota state as of now: attempts of
// the last 24 hours and totals for the current UTC month.
func (s *Store) QuotaHistory(ctx context.Context, now time.Time) (map[string]router.History, error) {
	out := map[string]router.History{}
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, at, audio_seconds FROM attempts WHERE at > ? ORDER BY at`,
		now.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var at int64
		var sec float64
		if err := rows.Scan(&p, &at, &sec); err != nil {
			return nil, err
		}
		h := out[p]
		h.Events = append(h.Events, router.Event{At: time.UnixMilli(at), Seconds: sec})
		out[p] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = s.db.QueryContext(ctx,
		`SELECT provider, COUNT(*), SUM(audio_seconds), SUM(cost_usd) FROM attempts WHERE at >= ? GROUP BY provider`,
		router.MonthStart(now).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var n int
		var sec, cost float64
		if err := rows.Scan(&p, &n, &sec, &cost); err != nil {
			return nil, err
		}
		h := out[p]
		h.MonthRequests, h.MonthSeconds, h.MonthCost = n, sec, cost
		out[p] = h
	}
	return out, rows.Err()
}

type Totals struct {
	Requests     int     `json:"requests"`
	Succeeded    int     `json:"succeeded"`
	Failed       int     `json:"failed"`
	Fallbacks    int     `json:"fallbacks"` // succeeded only after another provider failed
	AudioSeconds float64 `json:"audioSeconds"`
	CostUSD      float64 `json:"costUSD"`
	AvgLatencyMs float64 `json:"avgLatencyMs"`
}

type ProviderUsage struct {
	Provider     string  `json:"provider"`
	Attempts     int     `json:"attempts"`
	Succeeded    int     `json:"succeeded"`
	Failed       int     `json:"failed"`
	AudioSeconds float64 `json:"audioSeconds"`
	CostUSD      float64 `json:"costUSD"`
	AvgLatencyMs float64 `json:"avgLatencyMs"`
}

type Usage struct {
	Since     time.Time       `json:"since"`
	Project   string          `json:"project,omitempty"`
	Totals    Totals          `json:"totals"`
	Providers []ProviderUsage `json:"providers"`
	Projects  []ProjectUsage  `json:"projects,omitempty"`
}

type ProjectUsage struct {
	Project      string  `json:"project"`
	Requests     int     `json:"requests"`
	AudioSeconds float64 `json:"audioSeconds"`
	CostUSD      float64 `json:"costUSD"`
}

// Usage aggregates the log since a time; project "" means all projects.
func (s *Store) Usage(ctx context.Context, since time.Time, project string) (*Usage, error) {
	u := &Usage{Since: since, Project: project, Providers: []ProviderUsage{}}
	ms := since.UnixMilli()

	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(ok),0), COALESCE(SUM(ok AND attempts > 1),0),
			COALESCE(SUM(CASE WHEN ok THEN audio_seconds END),0), COALESCE(SUM(cost_usd),0), COALESCE(AVG(latency_ms),0)
		FROM requests WHERE at >= ? AND (? = '' OR project = ?)`, ms, project, project).
		Scan(&u.Totals.Requests, &u.Totals.Succeeded, &u.Totals.Fallbacks, &u.Totals.AudioSeconds, &u.Totals.CostUSD, &u.Totals.AvgLatencyMs)
	if err != nil {
		return nil, err
	}
	u.Totals.Failed = u.Totals.Requests - u.Totals.Succeeded

	rows, err := s.db.QueryContext(ctx, `SELECT a.provider, COUNT(*), SUM(a.ok), SUM(a.audio_seconds), SUM(a.cost_usd),
			AVG(CASE WHEN a.ok THEN a.latency_ms END)
		FROM attempts a JOIN requests r ON r.id = a.request_id
		WHERE a.at >= ? AND (? = '' OR r.project = ?)
		GROUP BY a.provider ORDER BY COUNT(*) DESC`, ms, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ProviderUsage
		var avg sql.NullFloat64
		if err := rows.Scan(&p.Provider, &p.Attempts, &p.Succeeded, &p.AudioSeconds, &p.CostUSD, &avg); err != nil {
			return nil, err
		}
		p.Failed, p.AvgLatencyMs = p.Attempts-p.Succeeded, avg.Float64
		u.Providers = append(u.Providers, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if project != "" {
		return u, nil
	}

	rows, err = s.db.QueryContext(ctx, `SELECT project, COUNT(*), SUM(CASE WHEN ok THEN audio_seconds ELSE 0 END), SUM(cost_usd)
		FROM requests WHERE at >= ? GROUP BY project ORDER BY SUM(cost_usd) DESC`, ms)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ProjectUsage
		if err := rows.Scan(&p.Project, &p.Requests, &p.AudioSeconds, &p.CostUSD); err != nil {
			return nil, err
		}
		u.Projects = append(u.Projects, p)
	}
	return u, rows.Err()
}

type RequestRow struct {
	ID           string    `json:"id"`
	At           time.Time `json:"at"`
	Project      string    `json:"project"`
	Strategy     string    `json:"strategy"`
	OK           bool      `json:"ok"`
	Status       int       `json:"status"`
	ErrorCode    string    `json:"errorCode,omitempty"`
	Error        string    `json:"error,omitempty"`
	Provider     string    `json:"provider,omitempty"`
	Model        string    `json:"model,omitempty"`
	Language     string    `json:"language,omitempty"`
	AudioSeconds float64   `json:"audioSeconds"`
	CostUSD      float64   `json:"costUSD"`
	LatencyMs    int64     `json:"latencyMs"`
	Attempts     int       `json:"attempts"`
}

// Recent lists the latest requests, newest first.
func (s *Store) Recent(ctx context.Context, limit int, project string) ([]RequestRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, project, strategy, ok, status, error_code, error, provider, model,
			language, audio_seconds, cost_usd, latency_ms, attempts
		FROM requests WHERE (? = '' OR project = ?) ORDER BY at DESC LIMIT ?`, project, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RequestRow{}
	for rows.Next() {
		var r RequestRow
		var at int64
		if err := rows.Scan(&r.ID, &at, &r.Project, &r.Strategy, &r.OK, &r.Status, &r.ErrorCode, &r.Error,
			&r.Provider, &r.Model, &r.Language, &r.AudioSeconds, &r.CostUSD, &r.LatencyMs, &r.Attempts); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(at).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}
