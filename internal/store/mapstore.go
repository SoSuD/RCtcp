package store

import (
	"github.com/google/uuid"
	"net/http"
	"sync"
)

type PreparedRequest struct {
	Request *http.Request
	Count   int
	NextUrl string
	Port    string
}

type Store struct {
	Storage map[uuid.UUID]PreparedRequest
	mu      *sync.RWMutex
}
