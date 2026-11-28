package buildinfo

import "testing"

func TestStampedCommitWinsAndUnstampedNeverEmpty(t *testing.T) {
	old := Commit
	defer func() { Commit = old }()
	Commit = "abc1234"
	if ID() != "abc1234" || Map("client")["commit"] != "abc1234" || Map("client")["component"] != "client" {
		t.Fatalf("stamped build reported %v", Map("client"))
	}
	Commit = ""
	if ID() == "" {
		t.Fatal("an unstamped build must still report something")
	}
}
