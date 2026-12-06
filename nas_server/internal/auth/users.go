// Package auth owns NAS accounts; these identities are independent of Linux users.
package auth

import (
	"errors"

	"rag.local/nas/pkg/adminapi"
)

var (
	ErrInvalid      = errors.New("invalid account setting")
	ErrUserExists   = errors.New("user already exists")
	ErrUserNotFound = errors.New("user not found")
)

type User struct {
	Name       string
	QuotaBytes int64
	MaxObjects *int64
	Status     string
	// Repositories is how many repositories the account owns; storage keeps it current.
	Repositories int64
}

func NewUser(name string, quota int64, objects *int64) (User, error) {
	if !adminapi.ValidUsername(name) || quota <= 0 || (objects != nil && *objects <= 0) {
		return User{}, ErrInvalid
	}
	return User{Name: name, QuotaBytes: quota, MaxObjects: objects, Status: "active"}, nil
}
