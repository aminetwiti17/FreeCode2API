package server

import (
	"log"
	"strconv"
	"strings"
)

func fmtSscan(s string, v *int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	*v = n
	return 1, nil
}

func logServerError(message string) {
	log.Printf("%s", message)
}
