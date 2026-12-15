package integration_test

import "guild.dev/tests/harness"

const (
	testMasterKeyHex = harness.TestMasterKeyHex
)

type (
	noopPushSender = harness.NoopPushSender
)

var (
	newTestConfig       = harness.NewTestConfig
	performOIDCLogin    = harness.PerformOIDCLogin
	doJSON              = harness.DoJSON
	newMockSubstrateEnv = harness.NewMockSubstrateEnv
	newMockMCPServer    = harness.NewMockMCPServer
	callMCPJSONRPC      = harness.CallMCPJSONRPC
	waitForCondition    = harness.WaitForCondition
)
