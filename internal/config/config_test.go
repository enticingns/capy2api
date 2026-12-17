package config

import (
	"testing"
	"time"
)

func TestMaxBodyDefaultsAndEnv(t *testing.T) {
	c := Defaults()
	if c.Server.MaxBodyMB != 32 {
		t.Fatalf("default max_body_mb = %d, want 32", c.Server.MaxBodyMB)
	}
	t.Setenv("CAPY2API_MAX_BODY_MB", "64")
	c.applyEnv()
	if c.Server.MaxBodyMB != 64 {
		t.Fatalf("env max_body_mb = %d, want 64", c.Server.MaxBodyMB)
	}
	t.Setenv("CAPY2API_MAX_BODY_MB", "invalid")
	c.applyEnv()
	if c.Server.MaxBodyMB != 64 {
		t.Fatalf("invalid env changed max_body_mb = %d, want 64", c.Server.MaxBodyMB)
	}
}

func TestStreamHeartbeatAndReasoningDefaultsAndEnv(t *testing.T) {
	c := Defaults()
	if c.Server.HeartbeatInterval.Std() != 10*time.Second {
		t.Fatalf("default heartbeat_interval = %s, want 10s", c.Server.HeartbeatInterval.Std())
	}
	if !c.Server.ReasoningAsContent {
		t.Fatal("default reasoning_as_content = false, want true")
	}
	t.Setenv("CAPY2API_HEARTBEAT_INTERVAL", "3s")
	t.Setenv("CAPY2API_REASONING_AS_CONTENT", "0")
	c.applyEnv()
	if c.Server.HeartbeatInterval.Std() != 3*time.Second {
		t.Fatalf("env heartbeat_interval = %s, want 3s", c.Server.HeartbeatInterval.Std())
	}
	if c.Server.ReasoningAsContent {
		t.Fatal("env reasoning_as_content=0 did not disable fallback")
	}
	t.Setenv("CAPY2API_HEARTBEAT_INTERVAL", "off")
	t.Setenv("CAPY2API_REASONING_AS_CONTENT", "1")
	c.applyEnv()
	if c.Server.HeartbeatInterval.Std() != 0 {
		t.Fatalf("heartbeat_interval=off gave %s, want 0", c.Server.HeartbeatInterval.Std())
	}
	if !c.Server.ReasoningAsContent {
		t.Fatal("env reasoning_as_content=1 did not enable fallback")
	}
}
