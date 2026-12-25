package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/skoowoo/axle/agsh/policy"
)

func TestUserRejectionReasonNotMaskedByCategory(t *testing.T) {
	ws := t.TempDir()
	sh, err := New(Config{
		Dir:      ws,
		Policy:   policy.NewEngine(policy.Config{Mode: policy.ModeSafe, PathGuard: policy.NewPathGuard(policy.PathGuardConfig{Root: ws})}),
		Approver: DenyApprover{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	res := sh.Run(context.Background(), "rm -rf foo")
	if !res.Denied || res.ExitCode != 126 {
		t.Fatalf("expected denial, got %+v", res)
	}
	if !strings.Contains(res.DenyReason, "user denied approval") {
		t.Fatalf("expected user denied approval reason, got %q", res.DenyReason)
	}
	if strings.Contains(res.DenyReason, "destructive command") {
		t.Fatalf("user denial must not masquerade as policy destructive deny: %q", res.DenyReason)
	}

	shFeedback, err := New(Config{
		Dir:    ws,
		Policy: policy.NewEngine(policy.Config{Mode: policy.ModeSafe, PathGuard: policy.NewPathGuard(policy.PathGuardConfig{Root: ws})}),
		Approver: ApproverFunc(func(context.Context, ApprovalRequest) (bool, error) {
			return false, &RejectionError{Reason: "keep it as one commit"}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer shFeedback.Close()

	res2 := shFeedback.Run(context.Background(), "git reset --hard HEAD")
	if !res2.Denied || !strings.Contains(res2.DenyReason, "user denied approval: keep it as one commit") {
		t.Fatalf("expected feedback rejection reason, got %+v", res2)
	}
}
