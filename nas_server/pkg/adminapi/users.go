package adminapi

import "regexp"

const UsersPath = "/users"

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func ValidUsername(name string) bool { return usernamePattern.MatchString(name) }

type CreateUserRequest struct {
	Username   string `json:"username"`
	QuotaBytes int64  `json:"quota_bytes"`
	MaxObjects *int64 `json:"max_objects"`
}

type User struct {
	Username        string `json:"username"`
	QuotaBytes      int64  `json:"quota_bytes"`
	MaxObjects      *int64 `json:"max_objects"`
	Status          string `json:"status"`
	RepositoryCount int64  `json:"repository_count"`
}
