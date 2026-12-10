package integration_test

import "guild.dev/tests/harness"

const (
	testMasterKeyHex    = harness.TestMasterKeyHex
	mockManagedAgentUID = harness.MockManagedAgentUID
)

type (
	mockK8sHarness = harness.MockK8sHarness
	noopPushSender = harness.NoopPushSender
)

var (
	newTestConfig          = harness.NewTestConfig
	performOIDCLogin       = harness.PerformOIDCLogin
	doJSON                 = harness.DoJSON
	newMockA2AServer       = harness.NewMockA2AServer
	newMockMCPServer       = harness.NewMockMCPServer
	newRichMockK8sRegistry = harness.NewRichMockK8sRegistry
	makeTestActorJWT       = harness.MakeTestActorJWT
	callMCPJSONRPC         = harness.CallMCPJSONRPC
	waitForCondition       = harness.WaitForCondition
	streamSSE              = harness.StreamSSE
	writeSSEFrame          = harness.WriteSSEFrame
)
