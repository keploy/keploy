package pkg

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func isTimedOut(err error) bool {
	return inErrorTree(err, func(e error) bool {
		t, ok := e.(interface{ Timeout() bool })
		return ok && t.Timeout()
	})
}

func isGRPCNoAnswer(err error) bool {
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.Canceled:
		return true
	}
	return false
}

func isGRPCCanceled(err error) bool {
	return status.Code(err) == codes.Canceled
}

// IsAppNoAnswer is a test helper classifying no-answer errors in pkg unit tests.
func IsAppNoAnswer(err error) bool {
	if err == nil {
		return false
	}
	if IsSendAborted(err) {
		return true
	}
	return isTimedOut(err) ||
		errors.Is(err, context.Canceled) ||
		isAnswerCutShort(err) ||
		isGRPCNoAnswer(err) ||
		errors.Is(err, ErrAnswerStalled)
}

// IsNoAnswerCanceled is a test helper classifying canceled no-answer errors in pkg unit tests.
func IsNoAnswerCanceled(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || isGRPCCanceled(err)
}
