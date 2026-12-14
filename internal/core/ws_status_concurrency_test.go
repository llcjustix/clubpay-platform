package core

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Concurrent guard and UI polls must each receive their own acknowledgement.
// Hold replies until every request is pending to expose ID collisions.
func TestWSConcurrentStatusReplies(t *testing.T) {
	const count = 128
	c := NewWSController("test", time.Second)
	client := &wsClient{externalPCID: "pc-1", send: make(chan any, count), done: make(chan struct{})}
	c.registerClient("pc-1", client)
	start := make(chan struct{})
	results := make(chan error, count)
	var ready sync.WaitGroup
	ready.Add(count)
	for i := 0; i < count; i++ {
		go func() {
			ready.Done()
			<-start
			status, err := c.GetPCStatus(context.Background(), "pc-1")
			if err == nil && (!status.AgentOnline || status.Status != "available") {
				err = fmt.Errorf("unexpected status: %+v", status)
			}
			results <- err
		}()
	}
	ready.Wait()
	close(start)
	commands := make([]commandMessage, 0, count)
	ids := map[string]bool{}
	for i := 0; i < count; i++ {
		select {
		case value := <-client.send:
			cmd := value.(commandMessage)
			if ids[cmd.CommandID] {
				t.Errorf("duplicate status command ID: %s", cmd.CommandID)
			}
			ids[cmd.CommandID] = true
			commands = append(commands, cmd)
		case <-time.After(2 * time.Second):
			t.Fatal("status request was not sent")
		}
	}
	for _, cmd := range commands {
		c.completeCommand(commandResult{
			CommandID: cmd.CommandID, Status: "ok",
			Payload: map[string]any{"pc_state": "FREE", "agent_critical": false},
		})
	}
	for i := 0; i < count; i++ {
		if err := <-results; err != nil {
			t.Errorf("status poll: %v", err)
		}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.pending) != 0 {
		t.Errorf("%d pending requests remain", len(c.pending))
	}
}
