package main

import (
	"testing"
)

// A Finish("done") whose completion notice cannot be stored must roll the whole thing back: the task stays
// claimed with no result, and a retry with the same token finishes it with exactly one message.
func TestFinishNoticeRollback(t *testing.T) {
	s := newStore(t, newClock())
	task, err := s.CreateTask("claude", "neon", "do it", "body", 0)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim("neon", ClaimReq{TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if claim.Token == "" {
		t.Fatal("claim returned no token")
	}

	// Force the notice insert to fail: any message insert aborts.
	const trig = `CREATE TRIGGER test_fail_msg BEFORE INSERT ON messages
	BEGIN SELECT RAISE(ABORT, 'test: insert refused'); END`
	if _, err := s.db.Exec(trig); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	defer s.db.Exec(`DROP TRIGGER IF EXISTS test_fail_msg`)

	if _, err := s.Finish("neon", task.ID, "done", claim.Token, "fixed", 0); err == nil {
		t.Fatal("finish with a failing notice insert must return an error")
	}

	// Rollback: the task is still claimed by neon with an empty result.
	tasks, err := s.Tasks("neon", TaskFilter{})
	if err != nil {
		t.Fatalf("tasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("tasks = %+v, want 1", tasks)
	}
	if tasks[0].State != "claimed" || tasks[0].Holder != "neon" || tasks[0].Result != "" {
		t.Fatalf("after failed finish: %+v, want claimed by neon with empty result", tasks[0])
	}

	// Drop the trigger and retry with the same token: done, and exactly one completion message.
	if _, err := s.db.Exec(`DROP TRIGGER test_fail_msg`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	got, err := s.Finish("neon", task.ID, "done", claim.Token, "fixed", 0)
	if err != nil {
		t.Fatalf("retry finish: %v", err)
	}
	if got.State != "done" || got.Result != "fixed" {
		t.Fatalf("retry finish = %+v, want done with result %q", got, "fixed")
	}
	msgs, err := s.Inbox("claude", false)
	if err != nil {
		t.Fatalf("inbox: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("claude inbox = %d messages (%+v), want exactly 1", len(msgs), msgs)
	}
	if msgs[0].Re != task.ID {
		t.Fatalf("message %s is about %s, want task %s", msgs[0].ID, msgs[0].Re, task.ID)
	}
}
