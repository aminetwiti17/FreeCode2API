package server

import (
	"context"
	"errors"
	"log"
)

// statusClientClosedRequest 是下游客户端主动断开（nginx 约定的 499）。
const statusClientClosedRequest = 499

// canceledError 判定错误是否来自下游客户端断开：这不是上游故障，不该记成错误。
func canceledError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func logServerError(message string) {
	log.Printf("%s", message)
}
