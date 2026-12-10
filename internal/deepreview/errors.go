package deepreview

import (
	"errors"
	"fmt"
)

var ErrDeepReview = errors.New("deepreview error")

type DeepReviewError struct {
	Message string
	Cause   error
}

func (e *DeepReviewError) Error() string {
	return e.Message
}

func (e *DeepReviewError) Is(target error) bool {
	return target == ErrDeepReview
}

func (e *DeepReviewError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return e.Cause
	}
	return ErrDeepReview
}

func NewDeepReviewError(format string, args ...any) error {
	return &DeepReviewError{Message: fmt.Sprintf(format, args...)}
}

func WrapDeepReviewError(format string, args ...any) error {
	wrapped := fmt.Errorf(format, args...)
	return &DeepReviewError{
		Message: wrapped.Error(),
		Cause:   wrapped,
	}
}

func wrapDeepReviewErrorCause(cause error, format string, args ...any) error {
	return &DeepReviewError{
		Message: fmt.Sprintf(format, args...),
		Cause:   cause,
	}
}

type CommandExecutionError struct {
	Message  string
	Command  []string
	Code     int
	Stdout   string
	Stderr   string
	TimedOut bool
	Canceled bool
}

func (e *CommandExecutionError) Error() string {
	return e.Message
}

func (e *CommandExecutionError) Unwrap() error {
	return ErrDeepReview
}
