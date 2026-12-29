package main

// secretStore — системное хранилище токена. nil: токен остается в файле настроек (0600), как на Windows и Linux.
type secretStore interface {
	Save(token string) error
	Load() (string, error)
	Delete() error
}

var secrets secretStore
