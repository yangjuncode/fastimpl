package scheduler

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/yangjuncode/fastimpl/forge"
	"github.com/yangjuncode/fastimpl/graph"
)

// TestAttentionReclaimTakeoversStaleClaimAndRedispatches 锁住人工接管主路径：
// 预检发现他人 assignee/看板占用与 stale claim 后，GUI 动作发 takeover、
// 替换 assignee，然后让节点回到正常调度并发出新一轮 claim。
func TestAttentionReclaimTakeoversStaleClaimAndRedispatches(t *testing.T) {
	taskLockDir(t)
	f := &fakeForge{
		authorID: 200,
		other:    map[int]bool{9: true},
		inFlight: map[int]bool{9: true},
	}
	f.addComment(9, claimLine(claimKindYes, "old-box", "old-token"), 200)
	sessions := &fakeSessions{}
	s, g, _ := runnableTask(t, f, sessions, nil)
	s.SetInteractiveAttention(true)
	key := graph.Key{ProjectID: 1, IID: 9}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()
	waitFor(t, "preflight failure parked for manual control", func() bool {
		n, ok := g.Lookup(key)
		return ok && n.State == graph.NeedsAttention && s.attentionControlFor(key) != nil
	})

	preview, err := s.ReclaimPreview(ctx, key)
	if err != nil {
		t.Fatalf("ReclaimPreview: %v", err)
	}
	if !preview.AssignedToOther || !preview.InFlight || len(preview.ActiveClaims) != 1 {
		t.Fatalf("preview = %+v, want other/inflight and one active claim", preview)
	}
	if preview.ActiveClaims[0].Instance != "old-box" || preview.ActiveClaims[0].Token != "old-token" {
		t.Fatalf("preview claim = %+v, want old-box/old-token", preview.ActiveClaims[0])
	}

	if _, err := s.ControlNode(ctx, key, NodeActionReclaim); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	waitFor(t, "worker redispatched and integrated after reclaim", func() bool {
		n, ok := g.Lookup(key)
		return ok && n.State == graph.Integrated
	})
	cancel()
	if err := <-runErr; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}

	f.mu.Lock()
	reassigned := append([]graph.Key{}, f.reassigned...)
	comments := append([]forge.IssueComment{}, f.comments[9]...)
	f.mu.Unlock()
	if len(reassigned) != 1 || reassigned[0] != key {
		t.Fatalf("reassigned = %v, want %v", reassigned, key)
	}
	var takeover, claims int
	for _, c := range comments {
		kind, inst, token, ok := parseClaim(c.Body)
		if !ok {
			continue
		}
		if kind == claimKindTakeover && inst == "old-box" && token == "old-token" {
			takeover++
		}
		if kind == claimKindYes {
			claims++
		}
	}
	if takeover != 1 {
		t.Fatalf("takeover markers = %d, want 1; comments=%v", takeover, comments)
	}
	if claims != 2 {
		t.Fatalf("claim markers = %d, want the original stale claim plus one new claim", claims)
	}
	active, err := activeClaims(comments)
	if err != nil {
		t.Fatal(err)
	}
	// 成功集成路径会 release 新 claim；因此最终没有活跃 claim。这里真正要锁的是
	// 旧 claim 没因 takeover 复活，而不是 worker 的完成时序。
	for _, claim := range active {
		if claim.instance == "old-box" && claim.token == "old-token" {
			t.Fatalf("old claim is active after takeover: %+v", claim)
		}
	}
}

// TestAttentionReclaimFailureStaysParked replace-assignee 失败时不能把节点
// 放回队列；错误返回给调用方，attention 中也保留可诊断原因。
func TestAttentionReclaimFailureStaysParked(t *testing.T) {
	taskLockDir(t)
	f := &fakeForge{
		other:       map[int]bool{9: true},
		reassignErr: errors.New("permission denied"),
	}
	sessions := &fakeSessions{}
	s, g, _ := runnableTask(t, f, sessions, nil)
	s.SetInteractiveAttention(true)
	key := graph.Key{ProjectID: 1, IID: 9}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx) }()
	waitFor(t, "preflight failure parked", func() bool {
		n, ok := g.Lookup(key)
		return ok && n.State == graph.NeedsAttention && s.attentionControlFor(key) != nil
	})
	_, err := s.ControlNode(ctx, key, NodeActionReclaim)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("reclaim err = %v, want permission denied", err)
	}
	n, _ := g.Lookup(key)
	if n.State != graph.NeedsAttention {
		t.Fatalf("node state = %v, want needs attention", n.State)
	}
	rt, _ := s.runtime.lookup(key)
	if !strings.Contains(rt.Attention, "重新认领失败") {
		t.Fatalf("attention = %q, want reclaim failure", rt.Attention)
	}
	sessions.mu.Lock()
	started := len(sessions.started)
	sessions.mu.Unlock()
	if started != 0 {
		t.Fatalf("workers started = %d, want 0", started)
	}
	cancel()
	if err := <-runErr; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v", err)
	}
}

// TestReclaimUnparkedRequiresActiveRun 没有 parked control 且调度轮次已结束时，
// 不允许只把图状态改回 Pending 造成“看起来待调度但无人执行”的假状态。
func TestReclaimUnparkedRequiresActiveRun(t *testing.T) {
	f := &fakeForge{}
	s, g, _ := runnableTask(t, f, &fakeSessions{}, nil)
	key := graph.Key{ProjectID: 1, IID: 9}
	g.SetState(key, graph.NeedsAttention)
	if _, err := s.ControlNode(context.Background(), key, NodeActionReclaim); err == nil ||
		!strings.Contains(err.Error(), "本轮调度已结束") {
		t.Fatalf("reclaim err = %v, want inactive run refusal", err)
	}
}

// TestReclaimUnparkedRefusesExistingLocalLock unparked 接管没有任务 goroutine
// 负责清理本机锁；锁仍存在时不能只做远端 takeover，否则会把活跃/未确认的
// 本机现场与远端指派状态改分叉。
func TestReclaimUnparkedRefusesExistingLocalLock(t *testing.T) {
	taskLockDir(t)
	f := &fakeForge{}
	s, g, repoDir := runnableTask(t, f, &fakeSessions{}, nil)
	key := graph.Key{ProjectID: 1, IID: 9}
	g.SetState(key, graph.NeedsAttention)
	lockPath := TaskLockPath(repoDir, key.IID)
	if err := os.WriteFile(lockPath, []byte(lockContent(12345, testInstanceID, "stale-token")), 0o600); err != nil {
		t.Fatal(err)
	}
	s.runActive.Store(true)
	defer s.runActive.Store(false)

	if _, err := s.ControlNode(context.Background(), key, NodeActionReclaim); err == nil ||
		!strings.Contains(err.Error(), "本机任务锁仍存在") {
		t.Fatalf("reclaim err = %v, want local lock refusal", err)
	}
	f.mu.Lock()
	notes := append([]string(nil), f.notes...)
	f.mu.Unlock()
	if len(notes) != 0 {
		t.Fatalf("remote notes = %v, want no takeover/write while a local lock exists", notes)
	}
}

// TestAttentionReclaimStopFailureDoesNotTouchRemote 停止旧终端失败时必须
// 拒绝接管：不能先改远端 claim/assignee，把本机仍可能活着的现场与远端
// 状态改分叉；节点继续保持 parked，等待人工处理或重试。
func TestAttentionReclaimStopFailureDoesNotTouchRemote(t *testing.T) {
	f := &fakeForge{}
	sessions := &fakeSessions{stopErr: errors.New("stop failed")}
	s, _, _ := runnableTask(t, f, sessions, nil)
	key := graph.Key{ProjectID: 1, IID: 9}
	finish := finishKeep
	stopped := false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan taskResult, 1)
	go func() {
		results <- s.parkForAttention(ctx, key, "terminal-addr", "terminal-name", "", "", "", nil, nil, "problem", &finish, &stopped)
	}()
	waitFor(t, "attention control registered", func() bool { return s.attentionControlFor(key) != nil })

	_, err := s.ControlNode(ctx, key, NodeActionReclaim)
	if err == nil || !strings.Contains(err.Error(), "停止旧终端失败") {
		t.Fatalf("reclaim err = %v, want terminal stop refusal", err)
	}
	if s.attentionControlFor(key) == nil {
		t.Fatal("attention control disappeared after a rejected reclaim")
	}
	select {
	case res := <-results:
		t.Fatalf("park exited after a rejected reclaim: %+v", res)
	default:
	}
	f.mu.Lock()
	notes := append([]string(nil), f.notes...)
	f.mu.Unlock()
	if len(notes) != 0 {
		t.Fatalf("remote notes = %v, want no claim/assignee write after terminal stop failure", notes)
	}
}
