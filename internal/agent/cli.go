package agent

import "errors"

// Main handles `agentsmith agent [run]`. Owned by the agent worker.
func Main(args []string) error { return errors.New("agent: not implemented") }

// JoinMain handles `agentsmith join <url> <token>`.
func JoinMain(args []string) error { return errors.New("join: not implemented") }

// StatusMain handles `agentsmith status`.
func StatusMain(args []string) error { return errors.New("status: not implemented") }
