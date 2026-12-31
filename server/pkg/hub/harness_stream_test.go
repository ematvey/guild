package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
)

func nextSinkFrame(t *testing.T, sink *SocketSink, timeout time.Duration) ServerFrame {
	t.Helper()
	deadline := time.After(timeout)
	for {
		items, _, _, _, _, _ := sink.Drain()
		if len(items) > 0 {
			return items[0].Frame
		}
		select {
		case <-sink.Wake():
		case <-deadline:
			t.Fatal("timed out waiting for outbound SocketSink frame")
		}
	}
}

// TestHarnessStreamIDCorrelationAndDisconnect verifies the live-tested regression
// where OpenHarnessStream registers a stream_id distinct from MachineRequest's
// internal RPC request_id, and ensures events and control frames correlate
// cleanly and close promptly on machine disconnect.
func TestHarnessStreamIDCorrelationAndDisconnect(t *testing.T) {
	h := NewLiveHub()
	const (
		orgID     = "01a085ff-4ccd-7e91-809b-52eaf0eccad6"
		userID    = "01a09217-74f3-7441-8ddd-0efe8534b275"
		machineID = "ventura-test"
		streamID  = "stream-acp-001"
	)

	sink := NewSocketSink("", nil)
	member := &LiveMember{
		ConnID: "conn-1",
		UserID: userID,
		OrgID:  orgID,
		Sink:   sink,
	}
	if _, err := h.RegisterMachine(member, machineID, "inst-1"); err != nil {
		t.Fatalf("RegisterMachine: %v", err)
	}
	defer h.UnregisterMachine(machineID, member.ConnID)

	streamCh, closeStream, err := h.OpenHarnessStream(machineID, orgID, streamID)
	if err != nil {
		t.Fatalf("OpenHarnessStream: %v", err)
	}
	defer closeStream()

	// Simulate MachineRequest("harness_acp_start") carrying stream_id while using
	// its own distinct RPC request_id.
	reqDone := make(chan error, 1)
	go func() {
		_, rErr := h.MachineRequest(context.Background(), machineID, orgID, "harness_acp_start", map[string]any{
			"stream_id": streamID,
			"chat_id":   "chat-1",
			"harness":   "pi",
		}, 5*time.Second)
		reqDone <- rErr
	}()

	rpcFrame := nextSinkFrame(t, sink, 2*time.Second)
	if rpcFrame.Type != "machine_request" || rpcFrame.Op != "harness_acp_start" {
		t.Fatalf("unexpected outbound frame: %+v", rpcFrame)
	}
	if rpcFrame.RequestID == streamID {
		t.Fatalf("expected MachineRequest to use its own RPC RequestID, got streamID")
	}
	var payload map[string]any
	if err := json.Unmarshal(rpcFrame.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["stream_id"] != streamID {
		t.Fatalf("expected stream_id=%q in start payload, got %v", streamID, payload["stream_id"])
	}

	// Machine acknowledges the RPC using rpcFrame.RequestID...
	h.ResolveMachineResponse(member, rpcFrame.RequestID, true, json.RawMessage(`{"started":true}`), "")
	if err := <-reqDone; err != nil {
		t.Fatalf("MachineRequest returned error: %v", err)
	}

	// ...and streams harness_event frames using streamID (NOT rpcFrame.RequestID).
	evPayload := json.RawMessage(`{"type":"acp_event","event":{"kind":"delta","text":"hello"}}`)
	h.DeliverHarnessEvent(member, streamID, evPayload)

	select {
	case got := <-streamCh:
		if string(got) != string(evPayload) {
			t.Fatalf("unexpected stream payload: %s", string(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for correlated harness_event")
	}

	// Server sends harness_control back to machine using streamID.
	if err := h.SendHarnessControl(machineID, orgID, streamID, "steer", map[string]any{"text": "focus on tests"}); err != nil {
		t.Fatalf("SendHarnessControl: %v", err)
	}
	ctrl := nextSinkFrame(t, sink, 2*time.Second)
	if ctrl.Type != "harness_control" || ctrl.RequestID != streamID || ctrl.Op != "steer" {
		t.Fatalf("unexpected harness_control frame: %+v", ctrl)
	}

	// Unregistering the machine must close the open harness stream cleanly.
	h.UnregisterMachine(machineID, member.ConnID)
	select {
	case _, ok := <-streamCh:
		if ok {
			t.Fatal("expected streamCh to be closed on machine disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for streamCh close on disconnect")
	}
}

func TestHarnessStream_CrossReplicaNATS(t *testing.T) {
	b1, natsURL := bustest.Start(t)
	b2, err := bus.Connect(t.Context(), natsURL, nil)
	if err != nil {
		t.Fatalf("bus.Connect: %v", err)
	}
	t.Cleanup(b2.Close)

	podA := NewLiveHub()
	t.Cleanup(podA.Close)
	podA.AttachBus(b1)

	podB := NewLiveHub()
	t.Cleanup(podB.Close)
	podB.AttachBus(b2)

	const (
		orgID     = "01a085ff-4ccd-7e91-809b-52eaf0eccad6"
		userID    = "01a09217-74f3-7441-8ddd-0efe8534b275"
		machineID = "peer-replica-box"
		streamID  = "stream-cross-pod-001"
	)

	sink := NewSocketSink("", nil)
	member := &LiveMember{
		ConnID: "conn-podA-1",
		UserID: userID,
		OrgID:  orgID,
		Sink:   sink,
	}
	if _, err := podA.RegisterMachine(member, machineID, "inst-podA"); err != nil {
		t.Fatalf("RegisterMachine on podA: %v", err)
	}
	defer podA.UnregisterMachine(machineID, member.ConnID)

	// Wait for NATS subscription propagation on podA.
	time.Sleep(50 * time.Millisecond)

	// Pod B opens a harness stream to the machine connected on Pod A.
	streamCh, closeStream, err := podB.OpenHarnessStream(machineID, orgID, streamID)
	if err != nil {
		t.Fatalf("podB.OpenHarnessStream: %v", err)
	}
	defer closeStream()

	// Machine emits a harness_event on Pod A; Pod B must receive it.
	evPayload := json.RawMessage(`{"type":"acp_event","event":{"kind":"delta","text":"cross-pod"}}`)
	podA.DeliverHarnessEvent(member, streamID, evPayload)

	select {
	case got := <-streamCh:
		if string(got) != string(evPayload) {
			t.Fatalf("unexpected cross-pod payload: %s", string(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-pod harness_event")
	}

	// Pod B sends harness_control; machine socket on Pod A must receive it.
	if err := podB.SendHarnessControl(machineID, orgID, streamID, "steer", map[string]any{"text": "cross-pod steer"}); err != nil {
		t.Fatalf("podB.SendHarnessControl: %v", err)
	}
	ctrl := nextSinkFrame(t, sink, 2*time.Second)
	if ctrl.Type != "harness_control" || ctrl.RequestID != streamID || ctrl.Op != "steer" {
		t.Fatalf("unexpected cross-pod harness_control frame: %+v", ctrl)
	}

	// Machine disconnect on Pod A must close the remote stream on Pod B.
	podA.UnregisterMachine(machineID, member.ConnID)
	select {
	case _, ok := <-streamCh:
		if ok {
			t.Fatal("expected remote streamCh to close on machine disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for remote streamCh close on disconnect")
	}
}

func TestHarnessEventQueuePreservesToolEventsUnderBurst(t *testing.T) {
	q := newHarnessEventQueue(16)
	defer q.CloseImmediate()

	// Flood disposable deltas well past the watermark, interleaved with tool_call
	// and tool_call_update events, then a terminal completed frame.
	const wantToolEvents = 40
	for i := 0; i < 200; i++ {
		q.Push(json.RawMessage(`{"type":"acp_event","event":{"kind":"delta","text":"x"}}`))
	}
	for i := 0; i < wantToolEvents; i++ {
		if i%2 == 0 {
			q.Push(json.RawMessage(`{"type":"acp_event","event":{"kind":"tool_call","tool_call_id":"tc-1","tool_name":"exec"}}`))
		} else {
			q.Push(json.RawMessage(`{"type":"acp_event","event":{"kind":"tool_call_update","tool_call_id":"tc-1","tool_status":"completed"}}`))
		}
		q.Push(json.RawMessage(`{"type":"acp_event","event":{"kind":"thinking_delta","thinking":"t"}}`))
	}
	q.Push(json.RawMessage(`{"type":"completed","result":{"text":"done"}}`))
	q.CloseGraceful()

	gotToolEvents := 0
	gotCompleted := false
	for raw := range q.out {
		var frame struct {
			Type  string `json:"type"`
			Event *struct {
				Kind string `json:"kind"`
			} `json:"event"`
		}
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if frame.Type == "acp_event" && frame.Event != nil &&
			(frame.Event.Kind == "tool_call" || frame.Event.Kind == "tool_call_update") {
			gotToolEvents++
		}
		if frame.Type == "completed" {
			gotCompleted = true
		}
	}
	if gotToolEvents != wantToolEvents {
		t.Fatalf("expected all %d tool events preserved under burst, got %d", wantToolEvents, gotToolEvents)
	}
	if !gotCompleted {
		t.Fatal("expected completed frame preserved under burst")
	}
}
