// Package opsquery implements the shared filters and pagination for read-only inspections.
package opsquery

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

const (
	QueryTimeout  = 5 * time.Second
	maxAgeSeconds = 365 * 86400
)

var ErrInvalid = errors.New("invalid inspection query")

type Cursor struct {
	Time time.Time
	ID   string
}

func EncodeCursor(ts time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%d|%s", ts.UTC().UnixNano(), id))
}

func DecodeCursor(raw string) (Cursor, error) {
	if raw == "" {
		return Cursor{}, nil
	}
	if len(raw) > 256 {
		return Cursor{}, ErrInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return Cursor{}, ErrInvalid
	}
	stamp, id, found := strings.Cut(string(decoded), "|")
	if !found || id == "" || len(id) > 128 {
		return Cursor{}, ErrInvalid
	}
	unixNano, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || unixNano < 0 || unixNano%1000 != 0 {
		return Cursor{}, ErrInvalid
	}
	return Cursor{Time: time.Unix(0, unixNano).UTC(), ID: id}, nil
}

type Filter struct {
	TenantID      string
	ProjectID     string
	OwnerID       string
	Limit         int
	MinAgeSeconds int
	Cursor        Cursor
}

// Parse rejects malformed or unknown query parameters before a typo (such as tenantId)
// can silently broaden a cross-tenant inspection query.
func Parse(raw string, extraKeys ...string) (Filter, url.Values, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return Filter{}, nil, ErrInvalid
	}
	for key := range values {
		if !isAllowedKey(key, extraKeys) {
			return Filter{}, nil, ErrInvalid
		}
	}
	filter := Filter{
		TenantID:  values.Get("tenantID"),
		ProjectID: values.Get("projectID"),
		OwnerID:   values.Get("ownerID"),
	}
	if filter.TenantID == "" && (filter.ProjectID != "" || filter.OwnerID != "") {
		return Filter{}, nil, ErrInvalid
	}
	if filter.Limit, err = parseInt(values, "limit", 50, 1, 100); err != nil {
		return Filter{}, nil, err
	}
	if filter.MinAgeSeconds, err = parseInt(values, "minAgeSeconds", 0, 0, maxAgeSeconds); err != nil {
		return Filter{}, nil, err
	}
	if filter.Cursor, err = DecodeCursor(values.Get("cursor")); err != nil {
		return Filter{}, nil, err
	}
	return filter, values, nil
}

func isAllowedKey(key string, extraKeys []string) bool {
	switch key {
	case "tenantID", "projectID", "ownerID", "limit", "minAgeSeconds", "cursor":
		return true
	}
	for _, extra := range extraKeys {
		if key == extra {
			return true
		}
	}
	return false
}

func parseInt(values url.Values, name string, fallback, minValue, maxValue int) (int, error) {
	if !values.Has(name) {
		return fallback, nil
	}
	value, err := strconv.Atoi(values.Get(name))
	if err != nil || value < minValue || value > maxValue {
		return 0, ErrInvalid
	}
	return value, nil
}

// Apply narrows and orders a query using a static SQL anchor expression supplied by its caller.
func (f Filter) Apply(query *gorm.DB, anchor string) *gorm.DB {
	if f.TenantID != "" {
		query = query.Where("tenant_id = ?", f.TenantID)
	}
	if f.ProjectID != "" {
		query = query.Where("project_id = ?", f.ProjectID)
	}
	if f.OwnerID != "" {
		query = query.Where("owner_id = ?", f.OwnerID)
	}
	if f.MinAgeSeconds > 0 {
		query = query.Where(anchor+" <= statement_timestamp() - (? * interval '1 second')", f.MinAgeSeconds)
	}
	if f.Cursor.ID != "" {
		query = query.Where("("+anchor+", id) > (?, ?)", f.Cursor.Time, f.Cursor.ID)
	}
	return query.Order(anchor + " ASC, id ASC").Limit(f.Limit + 1)
}

func Paginate[T any](rows []T, limit int, anchor func(T) (time.Time, string)) ([]T, string) {
	if len(rows) <= limit {
		return rows, ""
	}
	ts, id := anchor(rows[limit-1])
	return rows[:limit], EncodeCursor(ts, id)
}

func (f Filter) Audit(ctx context.Context, service, inspection string, count int, extra ...any) {
	attrs := []any{
		"service", service, "inspection", inspection,
		"tenantID", f.TenantID, "projectID", f.ProjectID, "ownerID", f.OwnerID,
		"limit", f.Limit, "minAgeSeconds", f.MinAgeSeconds, "afterID", f.Cursor.ID,
		"afterTime", f.Cursor.Time, "count", count,
	}
	slog.InfoContext(ctx, "ops inspection", append(attrs, extra...)...)
}
