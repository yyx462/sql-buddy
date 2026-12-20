package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

const exactFloatDigits = 15

func MarshalCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func jsonValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case bool, string, int64, uint64:
		return x
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case uint:
		return uint64(x)
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case float32:
		return finiteFloat(float64(x))
	case float64:
		return finiteFloat(x)
	case []byte:
		return string(x)
	case time.Time:
		return timeString(x)
	case decimal.Decimal:
		return decimalNumber(x)
	case decimal.NullDecimal:
		if !x.Valid {
			return nil
		}
		return decimalNumber(x.Decimal)
	case uuid.UUID:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func decimalColumnValue(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return s
	}
	return decimalNumber(d)
}

func decimalNumber(d decimal.Decimal) any {
	if d.NumDigits() > exactFloatDigits {
		return d.String()
	}
	f, _ := d.Float64()
	return finiteFloat(f)
}

func isDecimalTypeName(name string) bool {
	return strings.Contains(strings.ToUpper(name), "DECIMAL")
}

func finiteFloat(f float64) any {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return f
}

func timeString(t time.Time) string {
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04:05.999999")
}

func valueSize(v any) int {
	if s, ok := v.(string); ok {
		return len(s)
	}
	return 8
}
