// Package apierr is the error type the API returns to clients.
package apierr

import "fmt"

// Error carries the HTTP status and a stable code that clients can branch on.
type Error struct {
	Status  int
	Code    string
	Message string
	Headers map[string]string
	// Statement는 묶음 요청에서 실패한 문장의 순번이다. 해당 없으면 -1.
	Statement int
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func New(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...), Statement: -1}
}

func (e *Error) WithHeader(k, v string) *Error {
	if e.Headers == nil {
		e.Headers = map[string]string{}
	}
	e.Headers[k] = v
	return e
}
