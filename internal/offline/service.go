package offline

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"emby-go/internal/clouddrive"
	"emby-go/internal/store"
)

type Service struct {
	db                *store.Store
	provider          func() (clouddrive.Provider, string, error)
	name              string
	configuredAccount func() (string, error)
	ctx               context.Context
	cancel            context.CancelFunc
	wake              chan struct{}
	cleanupWake       chan struct{}
	running           sync.Map
	wg                sync.WaitGroup
}

const pollInterval = time.Second
const idlePollMaxInterval = 5 * time.Second
const visibilityGrace = 30 * time.Second

func New(ctx context.Context, db *store.Store, provider func() (clouddrive.Provider, string, error)) *Service {
	return NewForProvider(ctx, db, provider, "115", func() (string, error) {
		connection, err := db.Cloud115Connection()
		return connection.AccountID, err
	})
}

// NewForProvider 为每个网盘建立独立队列，账号必须带调用方约定的命名空间。
func NewForProvider(ctx context.Context, db *store.Store, provider func() (clouddrive.Provider, string, error), name string, configuredAccount func() (string, error)) *Service {
	ctx, cancel := context.WithCancel(ctx)
	s := &Service{db: db, ctx: ctx, cancel: cancel, provider: provider, name: strings.TrimSpace(name), configuredAccount: configuredAccount, wake: make(chan struct{}, 2), cleanupWake: make(chan struct{}, 1)}
	// 两个下载槽和一个清理槽，避免慢请求占用整个账号；请求限速由网盘客户端负责。
	for _, cleanup := range []bool{false, false, true} {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			timer := time.NewTimer(pollInterval)
			defer timer.Stop()
			wake := s.wake
			if cleanup {
				wake = s.cleanupWake
			}
			interval := pollInterval
			for {
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				case <-wake:
					// 外部 Wake 信号到来时立即唤醒并重置为 1s 节奏。
					interval = pollInterval
				}
				busy := s.tickQueue(cleanup)
				if busy {
					interval = pollInterval
				} else {
					// 连续空转时按 1s -> 2s -> 4s -> 5s 退避，减少无任务时的数据库查询。
					interval *= 2
					if interval > idlePollMaxInterval {
						interval = idlePollMaxInterval
					}
				}
				timer.Reset(interval)
			}
		}()
	}
	return s
}

func (s *Service) brand() string {
	if s.name == "" {
		return "115"
	}
	return s.name
}

func (s *Service) configuredAccountID() (string, error) {
	if s.configuredAccount != nil {
		return s.configuredAccount()
	}
	if s.brand() == "115" {
		connection, err := s.db.Cloud115Connection()
		return connection.AccountID, err
	}
	return "", errors.New("未配置网盘账号查询")
}

func (s *Service) ownsTask(t store.OfflineTask) bool {
	if s.configuredAccount == nil {
		return true
	}
	account, err := s.configuredAccount()
	return err == nil && account != "" && t.AccountID == account
}

func allowsUnknownPendingFolder(p clouddrive.Provider) bool {
	capability, ok := p.(clouddrive.PendingTaskFolderUnknown)
	return ok && capability.PendingTaskFolderUnknown()
}

func (s *Service) Wake() {
	for i := 0; i < 2; i++ {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	select {
	case s.cleanupWake <- struct{}{}:
	default:
	}
}
func (s *Service) Wait()  { s.wg.Wait() }
func (s *Service) Close() { s.cancel(); s.Wait() }
func (s *Service) save(t store.OfflineTask, expected int64) error {
	err := s.db.UpdateOfflineTask(t, expected)
	if err != nil && !errors.Is(err, store.ErrConflict) && s.ctx.Err() == nil {
		slog.Error("保存 "+s.brand()+" 离线任务状态失败", "task_id", t.ID, "stage", t.Stage, "error", err)
	}
	return err
}

// 取消不撤销在途的远端创建；成功回执只补标识，不能恢复旧状态或绑定新提交。
func (s *Service) preserveCancelledSubmissionReceipt(submitted store.OfflineTask, id string) {
	if !validRemoteTaskID(id) || submitted.CacheFolderID == "" || submitted.CacheFolderID == "0" || submitted.CacheFolderID == submitted.FolderID || submitted.ExpiresAt <= 0 {
		return
	}
	for range 3 {
		current, err := s.db.OfflineTask(submitted.ID)
		if err != nil || !sameCancelledSubmission(submitted, current) || !s.ownsTask(current) || current.CacheExpired(time.Now().Unix()) {
			return
		}
		current.RemoteTaskID = id
		if err = s.save(current, current.Version); !errors.Is(err, store.ErrConflict) {
			return
		}
	}
}

// 阻塞操作前发布阶段，并同步推进版本，取消或重试后的旧任务不能继续提交。
func (s *Service) publishStage(t *store.OfflineTask, expected *int64, stage string) bool {
	if s.ctx.Err() != nil {
		return false
	}
	if t.Stage == stage && t.Error == "" {
		return true
	}
	t.Stage, t.Error = stage, ""
	if s.save(*t, *expected) != nil {
		return false
	}
	*expected = *expected + 1
	t.Version = *expected
	return true
}

// 旧的确定性身份任务只补本地标识；成功保存版本后才能查询远端。
func (s *Service) bindStableTaskID(p clouddrive.Provider, t *store.OfflineTask, expected *int64) bool {
	if !s.ownsTask(*t) {
		return false
	}
	id, stable, err := stableTaskID(p, *t)
	if !stable {
		return true
	}
	if err == nil && !validPrivateCacheIntent(*t) {
		err = &clouddrive.Error{Message: "缺少本任务专属缓存的持久归属，未查询远端记录", Retryable: true}
	}
	if err != nil {
		s.failTaskTracking(*t, *expected, "identity", s.brand()+" "+err.Error()+"；点击重试将重新添加磁力", err)
		return false
	}
	if t.RemoteTaskID == id {
		return true
	}
	t.RemoteTaskID = id
	if s.save(*t, *expected) != nil {
		return false
	}
	*expected = *expected + 1
	t.Version = *expected
	return true
}

func reconcileErrorCategory(err error) string {
	if err == nil {
		return "none"
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var remote *clouddrive.Error
	if errors.As(err, &remote) {
		switch {
		case remote.Auth:
			return "authentication"
		case remote.Retryable:
			return "retryable"
		case remote.Missing:
			return "missing"
		default:
			return "rejected"
		}
	}
	return "unknown"
}

func (s *Service) findRemoteTask(ctx context.Context, p clouddrive.Provider, t store.OfflineTask) (*clouddrive.RemoteTask, error) {
	level := slog.LevelDebug
	if t.Status == "queued" || t.Status == "submitting" {
		level = slog.LevelInfo
	}
	stage, operation := remoteTaskStage(p), "远端任务对账"
	if stage == "poll" {
		operation = "下载查询"
	}
	started := time.Now()
	slog.Log(ctx, level, s.brand()+" "+operation+"开始", "task_id", t.ID, "status", t.Status, "stage", stage)
	remote, err := lookupRemoteTask(ctx, p, t)
	if err != nil && !errors.Is(err, context.Canceled) {
		level = slog.LevelWarn
	}
	// 只记录固定错误类别，原始错误可能携带磁力、直链或认证凭据。
	slog.Log(ctx, level, s.brand()+" "+operation+"完成", "task_id", t.ID, "status", t.Status, "stage", stage, "elapsed_ms", time.Since(started).Milliseconds(), "error_category", reconcileErrorCategory(err), "found", remote != nil)
	return remote, err
}

func (s *Service) tick()        { s.tickQueue(false) }
func (s *Service) tickCleanup() { s.tickQueue(true) }

// tickQueue 领取并执行至多一个到期的下载或清理任务。
// 参数 cleanup 为 true 时处理缓存清理队列，否则处理下载队列。
// 返回 true 表示本次确实领取并处理了任务（或有凭证错误导致的失败落库，提示队列仍活跃），
// 返回 false 表示无到期任务、未配置账号或读取失败；供调度循环据此调整空闲退避间隔。
func (s *Service) tickQueue(cleanup bool) bool {
	p, account, err := s.provider()
	if err != nil {
		handled := false
		if !cleanup {
			if configured, e := s.configuredAccountID(); e == nil && configured != "" {
				if tasks, e := s.db.DueOfflineTasks(configured, time.Now().Unix()); e == nil {
					for _, t := range tasks {
						s.fail(t, t.Version, "configuration", &clouddrive.Error{Message: s.brand() + " 凭证无法装载，请检查密钥并重新授权", Auth: true})
						handled = true
					}
				}
			}
		}
		return handled
	}
	if account == "" {
		return false
	}
	var tasks []store.OfflineTask
	if cleanup {
		tasks, err = s.db.DueOfflineCleanup(account, time.Now().Unix())
	} else {
		tasks, err = s.db.DueOfflineTasks(account, time.Now().Unix())
	}
	if err != nil {
		if s.ctx.Err() == nil {
			slog.Error("读取 "+s.brand()+" 后台队列失败", "cleanup", cleanup, "error", err)
		}
		return false
	}
	for _, t := range tasks {
		if s.ctx.Err() != nil {
			return false
		}
		if _, busy := s.running.LoadOrStore(t.ID, true); busy {
			continue
		}
		func() {
			defer s.running.Delete(t.ID)
			// 获得任务槽后重新读取，另一个槽可能刚刚完成该任务。
			fresh, err := s.db.OfflineTask(t.ID)
			if err != nil || fresh.Version != t.Version || fresh.AccountID != account {
				return
			}
			if cleanup {
				s.cleanup(p, fresh)
			} else {
				s.process(p, fresh)
			}
		}()
		return true
	}
	return false
}
func (s *Service) process(p clouddrive.Provider, t store.OfflineTask) {
	if !s.ownsTask(t) {
		return
	}
	started := time.Now()
	due := t.NextPoll
	if due == 0 {
		due = t.UpdatedAt
	}
	if due == 0 {
		due = t.CreatedAt
	}
	slog.Debug(s.brand()+" 后台任务开始", "task_id", t.ID, "status", t.Status, "queue_delay_ms", max(0, time.Since(time.Unix(due, 0)).Milliseconds()))
	defer func() {
		slog.Debug(s.brand()+" 后台阶段耗时", "task_id", t.ID, "status", t.Status, "stage", t.Stage, "elapsed_ms", time.Since(started).Milliseconds())
	}()
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Minute)
	defer cancel()
	expected := t.Version
	if t.CacheExpired(time.Now().Unix()) {
		s.cleanup(p, t)
		return
	}
	if t.Status != "queued" && t.Status != "submitting" && t.Status != "downloading" && t.Status != "discovering" {
		return
	}
	deadline := t.Deadline
	if deadline == 0 {
		deadline = t.CreatedAt + 24*3600
	}
	if time.Now().Unix() > deadline {
		t.Resume = t.Status
		t.Status = "timed_out"
		t.Stage = "poll"
		t.Error = "离线任务等待超过 24 小时，可重试对账（不自动重新下载）"
		t.Retryable = true
		_ = s.save(t, expected)
		return
	}
	if _, direct := p.(clouddrive.TaskIDProvider); direct && t.RecoveryResultID != "" && (t.RecoveryFolderID != t.CacheFolderID || t.CacheFolderID == "" || t.CacheFolderID == "0" || t.CacheFolderID == t.FolderID) {
		err := &clouddrive.Error{Message: "恢复记录不属于当前任务缓存子目录，未删除远端记录", Retryable: true}
		s.failTaskTracking(t, expected, "recover", s.brand()+" "+err.Error()+"；点击重试将重新添加磁力", err)
		return
	}
	if _, stable, err := stableTaskID(p, t); stable {
		if err != nil {
			s.failTaskTracking(t, expected, "identity", s.brand()+" "+err.Error()+"；点击重试将重新添加磁力", err)
			return
		}
		if hasSubmittedTaskIntent(t) && !s.bindStableTaskID(p, &t, &expected) {
			return
		}
	}
	if t.RecoveryResultID != "" {
		if _, direct := p.(clouddrive.TaskIDProvider); direct && !validRemoteTaskID(t.RemoteTaskID) {
			s.failUntrackedTask(t, expected, "recover", nil)
			return
		}
		if !s.publishStage(&t, &expected, remoteTaskStage(p)) {
			return
		}
		s.recoverResult(ctx, p, t)
		return
	}
	if t.Status == "queued" {
		cache, ok := p.(clouddrive.CacheProvider)
		if !ok {
			message := "请更新为 Cookie 连接后提交缓存任务"
			if s.brand() != "115" {
				message = "请更新" + s.brand() + "凭据后提交缓存任务"
			}
			s.fail(t, expected, "configuration", &clouddrive.Error{Message: message, Auth: true})
			return
		}
		if !s.publishStage(&t, &expected, "cache") {
			return
		}
		root, err := p.Info(ctx, t.FolderID)
		if err != nil {
			s.fail(t, expected, "cache", err)
			return
		}
		if root.ID != t.FolderID || !root.Directory || root.Name != clouddrive.CacheFolderName || root.ParentID != "0" {
			message := "115 缓存根目录身份变化，请重新验证 Cookie 连接"
			if s.brand() != "115" {
				message = s.brand() + " 缓存根目录身份变化，请重新验证网盘连接"
			}
			s.fail(t, expected, "cache", &clouddrive.Error{Message: message})
			return
		}
		if t.CacheFolderID != "" {
			child, err := p.Info(ctx, t.CacheFolderID)
			if err == nil && (child.ID != t.CacheFolderID || !child.Directory || child.ParentID != t.FolderID || child.Name != "emby-go-"+t.ID) {
				err = &clouddrive.Error{Message: s.brand() + " 任务缓存子目录身份不匹配"}
			}
			if err != nil && !isMissing(err) {
				s.fail(t, expected, "cache", err)
				return
			}
			if isMissing(err) {
				t.CacheFolderID = ""
				if s.save(t, expected) != nil {
					return
				}
				expected++
				t.Version = expected
			}
		}
		if t.CacheFolderID == "" {
			reconcileFolder := t.ExpiresAt != 0
			// 创建目录前保存到期时间，即使返回目录 ID 丢失，也能恢复清理任务。
			if t.ExpiresAt == 0 {
				t.ExpiresAt = time.Now().Add(clouddrive.CacheLifetime).Unix()
				if s.save(t, expected) != nil {
					return
				}
				expected++
				t.Version = expected
			}
			var id string
			var err error
			// 新 UUID 不需要查询目录；已有持久创建意图时才对账不明确的远程写入。
			if reconcileFolder {
				id, err = findTaskCacheFolder(ctx, p, t, s.brand())
			}
			if err == nil && id == "" {
				id, err = cache.Mkdir(ctx, t.FolderID, "emby-go-"+t.ID)
			}
			if err != nil {
				s.fail(t, expected, "cache", err)
				return
			}
			child, err := p.Info(ctx, id)
			if err != nil {
				s.fail(t, expected, "cache", err)
				return
			}
			if child.ID != id || id == "" || id == "0" || id == t.FolderID || !child.Directory || child.ParentID != t.FolderID || child.Name != "emby-go-"+t.ID {
				s.fail(t, expected, "cache", &clouddrive.Error{Message: s.brand() + " 任务缓存子目录身份不匹配"})
				return
			}
			t.CacheFolderID = id
			if s.save(t, expected) != nil {
				return
			}
			expected++
			t.Version = expected
		}
	}
	if t.Status == "discovering" {
		s.discover(ctx, p, t, nil)
		return
	}
	if _, direct := p.(clouddrive.TaskIDProvider); direct {
		if t.Status == "queued" {
			// 新任务直接解析和提交，已有资源由本地绑定展示，不查询远端历史。
			s.submitTask(ctx, p, t, expected)
			return
		}
		if !validRemoteTaskID(t.RemoteTaskID) {
			s.failUntrackedTask(t, expected, "poll", nil)
			return
		}
	}
	stage := remoteTaskStage(p)
	// 已在下载的轮询状态本身可见，不为每次查询额外增加一次状态写入。
	if (stage == "poll" || t.Status == "queued" || t.Status == "submitting") && !s.publishStage(&t, &expected, stage) {
		return
	}
	remote, err := s.findRemoteTask(ctx, p, t)
	if err != nil {
		s.fail(t, expected, stage, err)
		return
	}
	remote = provenMissingTaskFolder(p, t, remote)
	if remote != nil {
		var result clouddrive.File
		if remote.Status == 2 {
			if remote.ResultID == "" || remote.ResultID == "0" || remote.ResultID == t.FolderID {
				s.fail(t, expected, "file", &clouddrive.Error{Message: s.brand() + " 未返回独立结果文件或目录，未重新提交", Retryable: true})
				return
			}
			result, err = p.Info(ctx, remote.ResultID)
			if isMissing(err) {
				s.prepareRecovery(ctx, p, t, remote, remote.ResultID)
				return
			}
			if err != nil {
				s.fail(t, expected, "file", err)
				return
			}
			if result.Directory && remote.FolderID != t.CacheFolderID {
				gone, err := resultGone(ctx, p, remote.ResultID, s.brand())
				if err != nil {
					s.fail(t, expected, "file", err)
					return
				}
				if gone {
					s.prepareRecovery(ctx, p, t, remote, remote.ResultID)
					return
				}
			}
		}
		unknownPending := allowsUnknownPendingFolder(p) && remote.FolderID == "" && remote.Status != 2
		if t.CacheFolderID != "" && remote.FolderID != t.CacheFolderID && !unknownPending {
			message := "该磁力已有任务，但不在本服务缓存子目录；不会使用或删除既有网盘文件"
			if stage == "poll" {
				message = "本次下载结果不在服务专属缓存子目录，未使用或删除外部网盘文件"
			}
			s.fail(t, expected, "cache", &clouddrive.Error{Message: message})
			return
		}
		t.Attempts = 0
		t.VisibilityUntil = 0
		t.Error = ""
		t.Stage = ""
		t.Progress = max(0, min(100, remote.Progress))
		t.NextPoll = time.Now().Add(pollInterval).Unix()
		switch remote.Status {
		case -1:
			t.Status = "failed"
			t.Stage = "remote"
			t.Error = s.brand() + " 离线下载失败（状态 -1），请检查网盘任务或选择其它磁力"
			t.Retryable = false
		case 2:
			t.Status = "discovering"
			t.ResultID = remote.ResultID
			t.NextPoll = 0
		case 0, 1:
			t.Status = "downloading"
			if stage == "poll" {
				t.Stage = "poll"
			}
		default:
			s.fail(t, expected, "poll", &clouddrive.Error{Message: s.brand() + " 返回未知离线状态"})
			return
		}
		if s.save(t, expected) == nil && t.Status == "discovering" {
			t.Version = expected + 1
			// 保留持久化与版本核验边界，在本轮内使用新鲜元数据完成扫描。
			s.discover(ctx, p, t, &result)
		}
		return
	}
	if t.Status != "queued" {
		if s.waitForVisibility(t, expected, stage, "任务已提交，等待 "+s.brand()+" 状态同步") {
			return
		}
		s.fail(t, expected, stage, &clouddrive.Error{Message: "暂未找到 " + s.brand() + " 本次任务；提交结果可能不明确，未再次提交", Retryable: true})
		return
	}
	s.submitTask(ctx, p, t, expected)
}

func (s *Service) submitTask(ctx context.Context, p clouddrive.Provider, t store.OfflineTask, expected int64) {
	if !s.ownsTask(t) {
		return
	}
	if t.CacheExpired(time.Now().Unix()) {
		s.cleanup(p, t)
		return
	}
	id, stable, identityErr := stableTaskID(p, t)
	if stable && identityErr == nil && !validPrivateCacheIntent(t) {
		identityErr = &clouddrive.Error{Message: "缺少本任务专属缓存的持久归属，未发送创建请求", Retryable: true}
	}
	if identityErr != nil {
		s.failTaskTracking(t, expected, "identity", s.brand()+" "+identityErr.Error()+"；点击重试将重新添加磁力", identityErr)
		return
	}
	// 创建边界同次保存稳定标识；网络结果不明时只能精确确认，不能自动再次添加。
	t.Status = "submitting"
	t.Resume = "submitting"
	t.Stage, t.Error = "submit", ""
	byID, direct := p.(clouddrive.TaskIDProvider)
	if stable {
		t.RemoteTaskID = id
	} else if direct {
		// 新提交的持久意图不能携带上一次下载的任务标识。
		t.RemoteTaskID = ""
	}
	if s.save(t, expected) != nil {
		return
	}
	expected++
	t.Version = expected
	submitted := t
	folder := t.CacheFolderID
	if folder == "" {
		folder = t.FolderID
	}
	var err error
	if direct {
		var id string
		id, err = byID.AddTask(ctx, t.Magnet, folder)
		if validRemoteTaskID(id) {
			if stable && id != t.RemoteTaskID {
				err = &clouddrive.Error{Message: "创建响应与本次稳定任务标识不匹配，未绑定其他任务", Retryable: true}
			} else {
				t.RemoteTaskID = id
			}
		} else if err == nil {
			err = &clouddrive.Error{Message: "创建响应缺少可用任务标识，提交结果不明确", Retryable: true}
		}
	} else {
		err = p.Add(ctx, t.Magnet, folder)
	}
	if err != nil {
		var submissionErr *clouddrive.Error
		if errors.As(err, &submissionErr) && submissionErr.NotSubmitted {
			// 只有明确证据表明创建请求尚未发送时，才允许重新进入提交队列。
			t.Status, t.Resume = "queued", "queued"
			t.RemoteTaskID = ""
		} else if direct && t.RemoteTaskID == "" {
			s.failUntrackedTask(t, expected, "submit", err)
			return
		}
		s.fail(t, expected, "submit", err)
		if direct && !stable && validRemoteTaskID(t.RemoteTaskID) {
			s.preserveCancelledSubmissionReceipt(submitted, t.RemoteTaskID)
		}
		return
	}
	t.Status = "downloading"
	t.VisibilityUntil = time.Now().Add(visibilityGrace).Unix()
	t.NextPoll = time.Now().Add(pollInterval).Unix()
	t.Error = ""
	t.Stage = ""
	if direct {
		t.Stage = "poll"
	}
	t.Attempts = 0
	if err := s.save(t, expected); direct && !stable && errors.Is(err, store.ErrConflict) {
		s.preserveCancelledSubmissionReceipt(submitted, t.RemoteTaskID)
	}
}

// 缺标识的模糊提交停止自动重写，由用户明确重试后重新进入提交队列。
func (s *Service) failUntrackedTask(t store.OfflineTask, expected int64, stage string, err error) {
	s.failTaskTracking(t, expected, stage, s.brand()+" 未取得远端任务标识，提交结果不明确；已停止自动提交。点击重试将重新添加磁力", err)
}

func (s *Service) failTaskTracking(t store.OfflineTask, expected int64, stage, message string, err error) {
	if s.ctx.Err() != nil {
		return
	}
	t.Resume, t.Status = t.Status, "failed"
	t.Stage = stage
	t.Error = message
	t.Retryable, t.NextPoll = true, 0
	t.Attempts++
	var remote *clouddrive.Error
	if errors.As(err, &remote) && remote.Auth {
		t.Status = "needs_auth"
	}
	_ = s.save(t, expected)
}

func (s *Service) waitForVisibility(t store.OfflineTask, expected int64, stage, message string) bool {
	if time.Now().Unix() >= t.VisibilityUntil {
		return false
	}
	t.Stage, t.Error, t.Attempts = stage, message, 0
	t.NextPoll = time.Now().Add(pollInterval).Unix()
	_ = s.save(t, expected)
	return true
}

func (s *Service) fail(t store.OfflineTask, expected int64, stage string, err error) {
	if s.ctx.Err() != nil {
		return
	}
	var e *clouddrive.Error
	if !errors.As(err, &e) {
		e = &clouddrive.Error{Message: s.brand() + " 网络或文件确认失败", Retryable: true}
	}
	t.Stage = stage
	t.Error = e.Message
	t.Retryable = e.Retryable || e.Auth
	t.Resume = t.Status
	t.Attempts++
	if e.Auth {
		t.Status = "needs_auth"
	} else if !e.Retryable || t.Attempts >= 8 {
		t.Status = "failed"
	} else {
		t.NextPoll = time.Now().Add(time.Duration(min(300, 10*(1<<min(t.Attempts, 5)))) * time.Second).Unix()
	}
	_ = s.save(t, expected)
}
func (s *Service) Cancel(id string, version int64) error {
	t, err := s.db.OfflineTask(id)
	if err != nil {
		return err
	}
	if !s.ownsTask(t) {
		return errors.New("任务不属于当前网盘账号")
	}
	if t.Version != version {
		return errors.New("任务已变化，请刷新后重试")
	}
	if t.CacheExpired(time.Now().Unix()) {
		return errors.New("缓存已到期，正在自动清理，不能取消清理")
	}
	if t.Status != "queued" && t.Status != "submitting" && t.Status != "downloading" && t.Status != "discovering" {
		return errors.New("任务已结束，无需再次取消；不会删除网盘文件")
	}
	t.Resume = t.Status
	t.Status = "cancelled"
	t.Error = "已取消本地等待，不删除或取消 " + s.brand() + " 网盘任务"
	t.Stage = "cancel"
	t.Retryable = true
	return s.save(t, version)
}
func (s *Service) Retry(id string, version int64) error {
	t, err := s.db.OfflineTask(id)
	if err != nil {
		return err
	}
	if !s.ownsTask(t) {
		return errors.New("任务不属于当前网盘账号")
	}
	if t.Version != version {
		return errors.New("任务已变化，请刷新后重试")
	}
	if t.CacheExpired(time.Now().Unix()) {
		return errors.New("缓存已到期；清理完成后请重新提交磁力下载")
	}
	if !t.Retryable || !(t.Status == "failed" || t.Status == "timed_out" || t.Status == "needs_auth" || t.Status == "cancelled") {
		return errors.New("当前任务不支持重试")
	}
	if s.retryWithoutTaskID(t) {
		// 用户明确选择重新添加；保留私有缓存归属和原到期时间，不再引用旧结果。
		t.Status, t.Resume = "queued", "queued"
		t.RemoteTaskID, t.ResultID = "", ""
		t.Files, t.Progress = []clouddrive.File{}, 0
		t.RecoveryFileID, t.RecoveryResultID, t.RecoveryFolderID = "", "", ""
		t.RecoveryRemoved, t.VisibilityUntil = false, 0
	} else {
		t.Status = t.Resume
		if t.Status != "queued" && t.Status != "submitting" && t.Status != "downloading" && t.Status != "discovering" {
			t.Status = "downloading"
		}
	}
	t.Error = ""
	t.Stage = ""
	t.Attempts = 0
	t.NextPoll = 0
	t.Deadline = time.Now().Add(24 * time.Hour).Unix()
	err = s.save(t, version)
	if err == nil {
		s.Wake()
	}
	return err
}
