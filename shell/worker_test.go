package shell

import "testing"

func TestRunWorkerRejectsBadArguments(t *testing.T) {
	cases := [][]string{
		nil,
		{WorkerFlag},
		{WorkerFlag, "v", "not-a-number", "echo hi"},
		{WorkerFlag, "v", "999999999999999999999", "echo hi"},
		{"wrong", "v", "0", "echo hi"},
	}
	for _, args := range cases {
		if code := RunWorker(args); code != 2 {
			t.Errorf("RunWorker(%q) = %d, want 2", args, code)
		}
	}
}
