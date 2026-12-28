package agent

import (
	"bytes"
	"encoding/json"
	"testing"
)

// 固定管理接口的字段、顺序与零值，避免内部快照新增字段时改变响应。
func TestManagementViewJSON(t *testing.T) {
	s := Status{
		AgentId: "private-agent",

		BaseURL:                    "http://127.0.0.1:18600",
		GracePeriod:                "20s",
		CapabilityDigest:           "digest",
		State:                      "Draining",
		LeaseStatus:                "stopped",
		AgentRunId:                 "run-1",
		SlotGeneration:             7,
		LastServiceName:            "demo",
		LastServicePort:            10500,
		Stopping:                   true,
		OfflineAction:              "drain",
		LastConnectedAt:            "2026-12-26T10:00:00Z",
		LastDisconnectedAt:         "2026-12-26T10:01:00Z",
		DisconnectCount:            2,
		LastEventType:              "disconnected",
		LastEventId:                "event-3",
		LastEventAt:                "2026-12-26T10:00:59Z",
		RegisterReplayCount:        4,
		RegisterReplayFailureCount: 1,
		LastErrorKind:              "sidecar_api",
		LastError:                  "offline pending",
		LastErrorAt:                "2026-12-26T10:01:01Z",
	}
	const snapshot = `{
		"connected": false, "registered": false, "state": "Draining", "lease_status": "stopped", "isolation_reason": "",
		"agent_run_id": "run-1", "slot_generation": 7, "last_service_name": "demo", "last_service_port": 10500, "capability_digest": "digest",
		"stopping": true, "offline_action": "drain", "remote_confirmed": false, "grace_period": "20s",
		"base_url": "http://127.0.0.1:18600", "last_connected_at": "2026-12-26T10:00:00Z", "last_disconnected_at": "2026-12-26T10:01:00Z", "disconnect_count": 2,
		"last_event_type": "disconnected", "last_event_id": "event-3", "last_event_at": "2026-12-26T10:00:59Z",
		"register_replay_count": 4, "register_replay_failure_count": 1,
		"last_error_kind": "sidecar_api", "last_error": "offline pending", "last_error_at": "2026-12-26T10:01:01Z"
	}`
	var want bytes.Buffer
	if err := json.Compact(&want, []byte(snapshot)); err != nil {
		t.Fatal(err)
	}

	got, err := json.Marshal(s.ManagementView())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("管理端口状态与预期不符，实际为 %s", got)
	}
}

func TestManagementViewRegistration(t *testing.T) {
	s := Status{
		Connected:       true,
		Registered:      true,
		IsolationReason: "lease lost",
		RemoteConfirmed: true,
	}
	got := s.ManagementView()
	if !got.Connected || !got.Registered || got.IsolationReason != s.IsolationReason || !got.RemoteConfirmed {
		t.Fatalf("管理端口未保留登记及下线回执 %+v", got)
	}
}
