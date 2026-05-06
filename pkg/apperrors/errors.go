package apperrors

import "fmt"

// AppError is a typed application error with HTTP status code.
type AppError struct {
	Code    int
	Message string
	Err     error
}

func (e *AppError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	return e.Message
}

func (e *AppError) Unwrap() error { return e.Err }

func New(code int, message string, err error) *AppError {
	return &AppError{Code: code, Message: message, Err: err}
}

func NotFound(resource string) *AppError {
	return New(404, resource+" not found", nil)
}

func Forbidden() *AppError {
	return New(403, "forbidden", nil)
}

func BadRequest(msg string) *AppError {
	return New(400, msg, nil)
}

func Internal(msg string, err error) *AppError {
	return New(500, msg, err)
}
