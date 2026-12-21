package db

import "errors"

// ErrNotFound is returned by Store methods when a queried row does not exist.
var ErrNotFound = errors.New("not found")

// ErrPasswordTooLong is returned when a password exceeds bcrypt's maximum length.
var ErrPasswordTooLong = errors.New("password exceeds maximum length of 72")
