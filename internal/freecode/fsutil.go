package freecode

import (
	"encoding/json"
	"os"
	"time"
)

func readFileString(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func jsonUnmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// loadLocalTimezone 返回 IANA 时区名（x-freecode-timezone 头）。
func loadLocalTimezone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	name := time.Local.String()
	if name == "" || name == "Local" {
		return ""
	}
	return name
}
