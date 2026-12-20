package main

import (
	"encoding/json"
	"time"
)

// job is one piece of work, as producers see it.
type job struct {
	ID             string          `json:"id"`
	Queue          string          `json:"queue"`
	Kind           string          `json:"kind"`
	Payload        json.RawMessage `json:"payload"`
	State          string          `json:"state"` // ready, leased, done, dead or cancelled
	RunAt          time.Time       `json:"run_at"`
	Attempts       int             `json:"attempts"`
	MaxAttempts    int             `json:"max_attempts"`
	UniqueKey      *string         `json:"unique_key,omitempty"`
	Worker         *string         `json:"worker,omitempty"`
	LastError      *string         `json:"last_error,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	FirstAttemptAt *time.Time      `json:"first_attempt_at,omitempty"`
	FinishedAt     *time.Time      `json:"finished_at,omitempty"`
}

// ANCHOR: lease
// lease is one attempt at a job, as the worker sees it. The token belongs to this attempt alone.
type lease struct {
	Token        string    `json:"token"`
	LeaseSeconds int       `json:"lease_seconds"`
	Job          leasedJob `json:"job"`
}

type leasedJob struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Attempt int             `json:"attempt"` // 1 for the first
}

// ANCHOR_END: lease
