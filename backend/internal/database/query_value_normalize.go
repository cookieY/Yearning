// query_value_normalize.go classifies SQL column types and normalizes query cursor cell values.
package database

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxSafeJSInt int64 = 1<<53 - 1 // 9007199254740991

type columnValueMode uint8

const (
	colModeFallback columnValueMode = iota
	colModeString
	colModeSafeInt
	colModeFloat
	colModeBool
	colModeDate
)

func isSafeJSInt(n int64) bool {
	return n >= -maxSafeJSInt && n <= maxSafeJSInt
}

// classifyColumnType maps a driver-reported SQL database type name to its semantic
// JSON column type and value normalization mode across MySQL-compatible and PostgreSQL drivers.
func classifyColumnType(dbType string) (string, columnValueMode) {
	t := strings.ToUpper(strings.TrimSpace(dbType))
	if t == "" {
		return "", colModeFallback
	}
	if idx := strings.IndexByte(t, '('); idx >= 0 {
		t = strings.TrimSpace(t[:idx])
	}
	parts := strings.Fields(t)
	filtered := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "UNSIGNED" || p == "SIGNED" || p == "ZEROFILL" {
			continue
		}
		filtered = append(filtered, p)
	}
	base := strings.Join(filtered, " ")
	switch base {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "INT2", "INT4", "OID", "YEAR":
		return "number", colModeSafeInt
	case "BIGINT", "INT8", "DECIMAL", "NEWDECIMAL", "NUMERIC":
		return "number", colModeString
	case "FLOAT", "DOUBLE", "FLOAT4", "FLOAT8", "REAL", "DOUBLE PRECISION":
		return "number", colModeFloat
	case "BOOL", "BOOLEAN":
		return "boolean", colModeBool
	case "DATE":
		return "string", colModeDate
	default:
		return "string", colModeString
	}
}

// normalizeValueWithMode sanitizes and normalizes a cell value using the column's SQL type mode.
// Text/string/unknown columns never undergo numeric coercion; BIGINT and DECIMAL preserve exact
// string representations; non-finite floats fall back to strings so JSON marshaling never fails.
func normalizeValueWithMode(v any, mode columnValueMode) QueryValue {
	if v == nil {
		return QueryValue{Kind: "null", Text: ""}
	}
	switch mode {
	case colModeString:
		return normalizeAsString(v)
	case colModeSafeInt:
		return normalizeAsSafeInt(v)
	case colModeFloat:
		return normalizeAsFloat(v)
	case colModeBool:
		return normalizeAsBool(v)
	case colModeDate:
		return normalizeAsDate(v)
	default:
		return normalizeAsFallback(v)
	}
}

func normalizeAsDate(v any) QueryValue {
	if t, ok := v.(time.Time); ok {
		return QueryValue{Kind: "string", Text: t.Format("2006-01-02")}
	}
	return normalizeAsString(v)
}

func normalizeString(s string) QueryValue {
	if len(s) > maxCellBytes || !utf8.ValidString(s) {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	return QueryValue{Kind: "string", Text: s}
}

func normalizeStringBytes(b []byte) QueryValue {
	if len(b) > maxCellBytes || !utf8.Valid(b) {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	return QueryValue{Kind: "string", Text: string(b)}
}

func normalizeFloat(f float64, bitSize int) QueryValue {
	text := strconv.FormatFloat(f, 'g', -1, bitSize)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return QueryValue{Kind: "string", Text: text}
	}
	return QueryValue{Kind: "float", Text: text}
}

func normalizeAsString(v any) QueryValue {
	switch t := v.(type) {
	case []byte:
		return normalizeStringBytes(t)
	case string:
		return normalizeString(t)
	case time.Time:
		return QueryValue{Kind: "string", Text: t.UTC().Format(time.RFC3339Nano)}
	case bool:
		return QueryValue{Kind: "string", Text: strconv.FormatBool(t)}
	case int64:
		return QueryValue{Kind: "string", Text: strconv.FormatInt(t, 10)}
	case uint64:
		return QueryValue{Kind: "string", Text: strconv.FormatUint(t, 10)}
	case float64:
		return QueryValue{Kind: "string", Text: strconv.FormatFloat(t, 'g', -1, 64)}
	case float32:
		return QueryValue{Kind: "string", Text: strconv.FormatFloat(float64(t), 'g', -1, 32)}
	default:
		return normalizeString(fmt.Sprintf("%v", t))
	}
}

func normalizeSafeIntText(b []byte) QueryValue {
	if len(b) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil && isSafeJSInt(n) {
		return QueryValue{Kind: "int", Text: strconv.FormatInt(n, 10)}
	}
	return normalizeStringBytes(b)
}

func normalizeSafeIntString(s string) QueryValue {
	if len(s) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && isSafeJSInt(n) {
		return QueryValue{Kind: "int", Text: strconv.FormatInt(n, 10)}
	}
	return normalizeString(s)
}

func normalizeAsSafeInt(v any) QueryValue {
	switch t := v.(type) {
	case int64:
		if isSafeJSInt(t) {
			return QueryValue{Kind: "int", Text: strconv.FormatInt(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatInt(t, 10)}
	case uint64:
		if t <= uint64(maxSafeJSInt) {
			return QueryValue{Kind: "int", Text: strconv.FormatUint(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatUint(t, 10)}
	case []byte:
		return normalizeSafeIntText(t)
	case string:
		return normalizeSafeIntString(t)
	default:
		return normalizeString(fmt.Sprintf("%v", t))
	}
}

func normalizeFloatText(b []byte) QueryValue {
	if len(b) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	if f, err := strconv.ParseFloat(string(b), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return QueryValue{Kind: "float", Text: strconv.FormatFloat(f, 'g', -1, 64)}
	}
	return normalizeStringBytes(b)
}

func normalizeFloatString(s string) QueryValue {
	if len(s) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return QueryValue{Kind: "float", Text: strconv.FormatFloat(f, 'g', -1, 64)}
	}
	return normalizeString(s)
}

func normalizeAsFloat(v any) QueryValue {
	switch t := v.(type) {
	case float64:
		return normalizeFloat(t, 64)
	case float32:
		return normalizeFloat(float64(t), 32)
	case int64:
		if isSafeJSInt(t) {
			return QueryValue{Kind: "int", Text: strconv.FormatInt(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatInt(t, 10)}
	case uint64:
		if t <= uint64(maxSafeJSInt) {
			return QueryValue{Kind: "int", Text: strconv.FormatUint(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatUint(t, 10)}
	case []byte:
		return normalizeFloatText(t)
	case string:
		return normalizeFloatString(t)
	default:
		return normalizeString(fmt.Sprintf("%v", t))
	}
}

func normalizeBoolText(b []byte) QueryValue {
	if len(b) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	switch strings.ToLower(strings.TrimSpace(string(b))) {
	case "true", "t", "1":
		return QueryValue{Kind: "bool", Text: "true"}
	case "false", "f", "0":
		return QueryValue{Kind: "bool", Text: "false"}
	default:
		return normalizeStringBytes(b)
	}
}

func normalizeBoolString(s string) QueryValue {
	if len(s) > maxCellBytes {
		return QueryValue{Kind: "bytes_placeholder", Text: cellPlaceholder}
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "1":
		return QueryValue{Kind: "bool", Text: "true"}
	case "false", "f", "0":
		return QueryValue{Kind: "bool", Text: "false"}
	default:
		return normalizeString(s)
	}
}

func normalizeAsBool(v any) QueryValue {
	switch t := v.(type) {
	case bool:
		return QueryValue{Kind: "bool", Text: strconv.FormatBool(t)}
	case int64:
		switch t {
		case 1:
			return QueryValue{Kind: "bool", Text: "true"}
		case 0:
			return QueryValue{Kind: "bool", Text: "false"}
		default:
			return QueryValue{Kind: "string", Text: strconv.FormatInt(t, 10)}
		}
	case []byte:
		return normalizeBoolText(t)
	case string:
		return normalizeBoolString(t)
	default:
		return normalizeString(fmt.Sprintf("%v", t))
	}
}

func normalizeAsFallback(v any) QueryValue {
	switch t := v.(type) {
	case bool:
		return QueryValue{Kind: "bool", Text: strconv.FormatBool(t)}
	case int64:
		if isSafeJSInt(t) {
			return QueryValue{Kind: "int", Text: strconv.FormatInt(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatInt(t, 10)}
	case uint64:
		if t <= uint64(maxSafeJSInt) {
			return QueryValue{Kind: "int", Text: strconv.FormatUint(t, 10)}
		}
		return QueryValue{Kind: "string", Text: strconv.FormatUint(t, 10)}
	case float64:
		return normalizeFloat(t, 64)
	case float32:
		return normalizeFloat(float64(t), 32)
	case []byte:
		return normalizeStringBytes(t)
	case string:
		return normalizeString(t)
	case time.Time:
		return QueryValue{Kind: "string", Text: t.UTC().Format(time.RFC3339Nano)}
	default:
		return normalizeString(fmt.Sprintf("%v", t))
	}
}
