package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/yangjuncode/fastimpl/forge"
	"github.com/yangjuncode/fastimpl/graph"
)

// ReclaimClaim 是一条仍活跃的 fastimpl 认领，供人工接管确认框展示。
type ReclaimClaim struct {
	CommentID int64
	AuthorID  int64
	Instance  string
	Token     string
	CreatedAt time.Time
}

// ReclaimPreview 是执行“重新认领给我”前重新读取到的远端现场。
type ReclaimPreview struct {
	Key             graph.Key
	Open            bool
	AssignedToMe    bool
	AssignedToOther bool
	Assignees       []string
	InFlight        bool
	ActiveClaims    []ReclaimClaim
	Attention       string
}

// ReclaimPreview 重新读取 issue 状态与认领评论，但不做任何写操作。
func (s *Scheduler) ReclaimPreview(ctx context.Context, key graph.Key) (ReclaimPreview, error) {
	if _, ok := s.g.Lookup(key); !ok {
		return ReclaimPreview{}, fmt.Errorf("节点 %v 不在当前依赖图中", key)
	}
	stateCh := s.readIssueStateAsync(ctx, key)
	type commentsRead struct {
		comments []forge.IssueComment
		err      error
	}
	commentsCh := make(chan commentsRead, 1)
	go func() {
		comments, err := s.forge.IssueComments(ctx, key.ProjectID, key.IID)
		commentsCh <- commentsRead{comments: comments, err: err}
	}()
	state := <-stateCh
	comments := <-commentsCh
	if state.err != nil {
		return ReclaimPreview{}, fmt.Errorf("read issue state: %w", state.err)
	}
	if comments.err != nil {
		return ReclaimPreview{}, fmt.Errorf("read issue comments: %w", comments.err)
	}
	active, err := activeClaims(comments.comments)
	if err != nil {
		return ReclaimPreview{}, err
	}
	out := ReclaimPreview{
		Key:             key,
		Open:            state.info.Open,
		AssignedToMe:    state.info.AssignedToMe,
		AssignedToOther: state.info.AssignedToOther,
		Assignees:       append([]string(nil), state.info.Assignees...),
		InFlight:        state.info.InFlight,
	}
	for _, claim := range active {
		out.ActiveClaims = append(out.ActiveClaims, ReclaimClaim{
			CommentID: claim.commentID,
			AuthorID:  claim.authorID,
			Instance:  claim.instance,
			Token:     claim.token,
			CreatedAt: claim.createdAt,
		})
	}
	if rt, ok := s.runtime.lookup(key); ok {
		out.Attention = rt.Attention
	}
	return out, nil
}

// postTakeoverMarker 发一条人工接管墓碑。它不删除旧 claim，也不表示
// 当前实例已经认领；新的 claim 仍由正常调度路径发布。
func (s *Scheduler) postTakeoverMarker(ctx context.Context, key graph.Key, claim activeClaim) error {
	line := claimLine(claimKindTakeover, claim.instance, claim.token)
	if err := s.forge.Note(ctx, key.ProjectID, key.IID, line); err != nil {
		return fmt.Errorf("post takeover marker for claim %s/%s: %w", claim.instance, claim.token, err)
	}
	s.log.Info("claim takeover marker posted", "key", key, "old_instance", claim.instance, "old_claim", claim.token, "old_comment", claim.commentID)
	return nil
}

// reclaimIssue 执行人工确认后的远端接管：退役当前全部活跃 claim，
// 把 assignee 替换为当前用户，最后重新读取验证。所有步骤都可安全重试：
// takeover 幂等，替换 assignee 也是幂等的。
func (s *Scheduler) reclaimIssue(ctx context.Context, key graph.Key) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	stateCh := s.readIssueStateAsync(ctx, key)
	type commentsRead struct {
		comments []forge.IssueComment
		err      error
	}
	commentsCh := make(chan commentsRead, 1)
	go func() {
		comments, err := s.forge.IssueComments(ctx, key.ProjectID, key.IID)
		commentsCh <- commentsRead{comments: comments, err: err}
	}()
	state := <-stateCh
	comments := <-commentsCh
	if state.err != nil {
		return fmt.Errorf("read issue state before reclaim: %w", state.err)
	}
	if comments.err != nil {
		return fmt.Errorf("read issue comments before reclaim: %w", comments.err)
	}
	if !state.info.Open {
		s.g.SetClosed(key, true)
		return fmt.Errorf("issue %v 已关闭，不能重新认领", key)
	}
	active, err := activeClaims(comments.comments)
	if err != nil {
		return err
	}
	for _, claim := range active {
		if err := s.postTakeoverMarker(ctx, key, claim); err != nil {
			return err
		}
	}
	if !state.info.AssignedToMe || state.info.AssignedToOther {
		if err := s.forge.ReassignToMe(ctx, key.ProjectID, key.IID); err != nil {
			return fmt.Errorf("reassign issue to current user: %w", err)
		}
	}

	// 最后验证必须重读：接管过程中可能有另一个实例刚好发布新 claim，
	// 也可能 assignee 修改没有生效。验证不过时绝不把节点重新入队。
	verifyStateCh := s.readIssueStateAsync(ctx, key)
	verifyCommentsCh := make(chan commentsRead, 1)
	go func() {
		items, err := s.forge.IssueComments(ctx, key.ProjectID, key.IID)
		verifyCommentsCh <- commentsRead{comments: items, err: err}
	}()
	verifyState := <-verifyStateCh
	verifyComments := <-verifyCommentsCh
	if verifyState.err != nil {
		return fmt.Errorf("verify issue state after reclaim: %w", verifyState.err)
	}
	if verifyComments.err != nil {
		return fmt.Errorf("verify issue comments after reclaim: %w", verifyComments.err)
	}
	info := verifyState.info
	if !info.Open {
		s.g.SetClosed(key, true)
		return fmt.Errorf("issue %v 已关闭，不能重新认领", key)
	}
	if !info.AssignedToMe || info.AssignedToOther {
		return fmt.Errorf("assignee 未确认替换为当前用户 (me=%v other=%v)", info.AssignedToMe, info.AssignedToOther)
	}
	if info.InFlight {
		return fmt.Errorf("issue 仍显示为占用中，不能安全重新调度")
	}
	remaining, err := activeClaims(verifyComments.comments)
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		winner := remaining[0]
		return fmt.Errorf("仍存在活跃认领 instance %s claim %s comment %d；可能接管期间有新实例加入", winner.instance, winner.token, winner.commentID)
	}
	s.g.SetClosed(key, false)
	s.g.SetInFlight(key, info.InFlight)
	s.log.Info("issue reclaimed by manual takeover", "key", key, "assignees", info.Assignees)
	return nil
}

// reclaimUnparkedNode 处理没有 parked control 的尾部场景（例如 Failed 节点）。
// 有 terminal 地址却没有 control 时拒绝直接操作：那会绕过 worker 生命周期。
func (s *Scheduler) reclaimUnparkedNode(ctx context.Context, key graph.Key) (string, error) {
	if !s.runActive.Load() {
		return "", fmt.Errorf("本轮调度已结束；请重新开始调度后再接管节点 %v", key)
	}
	n, ok := s.g.Lookup(key)
	if !ok {
		return "", fmt.Errorf("节点 %v 不在当前依赖图中", key)
	}
	if n.State != graph.NeedsAttention && n.State != graph.Failed {
		return "", fmt.Errorf("节点 %v 当前状态是 %s，不能重新认领", key, n.State)
	}
	if rt, ok := s.runtime.lookup(key); ok && rt.Addr != "" {
		return "", fmt.Errorf("节点 %v 仍有终端现场但没有控制通道；请先刷新或重新开始调度", key)
	}
	// unparked 路径没有任务 goroutine 可替我们清理本机资源。若本地锁仍在，
	// 它可能属于仍活跃的本机 worker，也可能是需要人工确认的 stale 锁；两种
	// 情况都不能只改远端 claim/assignee 后假装可以安全重派。
	lockPath := TaskLockPath(s.repo.Root, key.IID)
	if _, err := os.Stat(lockPath); err == nil {
		return "", fmt.Errorf("节点 %v 的本机任务锁仍存在（%s）；请确认无 worker 运行并清理锁后再接管", key, lockPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("检查节点 %v 的本机任务锁失败: %w", key, err)
	}
	if err := s.reclaimIssue(ctx, key); err != nil {
		return "", err
	}
	s.g.SetState(key, graph.Pending)
	s.runtime.setAttention(key, "")
	s.runtime.setReportReady(key, false)
	return fmt.Sprintf("节点 %v 已重新认领，等待重新调度", key), nil
}
