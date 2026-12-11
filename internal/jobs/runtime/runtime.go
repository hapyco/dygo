// Package runtime runs compiled Job handlers against durable Job Executions.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	jobstore "github.com/hapyco/dygo/internal/jobs/store"
	namegen "github.com/hapyco/dygo/internal/naming"
	"github.com/hapyco/dygo/pkg/dygo"
)

const (
	// DefaultPollInterval is the worker fallback interval when notifications are unavailable.
	DefaultPollInterval    = 60 * time.Second
	defaultShutdownTimeout = 30 * time.Second
	retentionInterval      = time.Hour
	retentionBatchSize     = 500
)

// Registry stores compiled Job handlers.
type Registry struct {
	handlers map[string]dygo.JobFunc
}

// Queue is one worker queue with effective concurrency.
type Queue struct {
	Name        string
	Concurrency int
}

// Worker runs Job Executions.
type Worker struct {
	Store       Store
	Registry    *Registry
	Queryer     db.RecordQueryer
	RecordHooks *db.RecordHookRegistry
	Stderr      io.Writer
}

// Store is the durable queue behavior the worker needs.
type Store interface {
	PruneTerminal(context.Context, []string, time.Time, int) (int, error)
	RecoverExpired(context.Context, time.Time) (int, error)
	RunDueSchedules(context.Context, []string, string, time.Time, int) (int, error)
	Claim(context.Context, []string, int, string, time.Time) ([]jobstore.Execution, error)
	NextRunAfter(context.Context, []string, time.Time) (*time.Time, error)
	NextScheduleRunAt(context.Context, []string, time.Time) (*time.Time, error)
	Complete(context.Context, jobstore.Execution, json.RawMessage, time.Time) error
	Fail(context.Context, jobstore.Execution, string, time.Time) error
	FailFinal(context.Context, jobstore.Execution, string, time.Time) error
	ExpireClaim(context.Context, jobstore.Execution, time.Time) error
	Enqueue(context.Context, string, string, json.RawMessage, jobstore.EnqueueOptions) (jobstore.Execution, error)
	CancelQueued(context.Context, string, time.Time) (jobstore.Execution, error)
	Retry(context.Context, string, string) (jobstore.Execution, error)
}

// NotificationListener waits for PostgreSQL queue notifications.
type NotificationListener interface {
	Wait(context.Context) (string, error)
	Close()
}

// Options configures one worker process.
type Options struct {
	Queues               []Queue
	WorkerID             string
	PollInterval         time.Duration
	ShutdownTimeout      time.Duration
	RetentionDays        int
	Once                 bool
	PollOnly             bool
	NotificationListener NotificationListener
	Now                  func() time.Time
}

// Result summarizes worker activity.
type Result struct {
	Recovered int
	Scheduled int
	Claimed   int
	Succeeded int
	Failed    int
}

// NewRegistry returns a Registry populated by compiled app registrars.
func NewRegistry(registrars []dygo.JobRegistrar) (*Registry, error) {
	registry := &Registry{handlers: map[string]dygo.JobFunc{}}
	adapter := registryAdapter{registry: registry}
	for index, registrar := range registrars {
		if registrar == nil {
			return nil, fmt.Errorf("job registrar %d is required", index+1)
		}
		if err := registrar(adapter); err != nil {
			return nil, fmt.Errorf("register job registrar %d: %w", index+1, err)
		}
	}
	return registry, nil
}

// RegisterJob stores one compiled Job handler.
func (r *Registry) RegisterJob(appName string, jobName string, fn dygo.JobFunc) error {
	if fn == nil {
		return fmt.Errorf("job %s/%s function is required", appName, jobName)
	}
	key, err := handlerKey(appName, jobName)
	if err != nil {
		return err
	}
	if r.handlers == nil {
		r.handlers = map[string]dygo.JobFunc{}
	}
	if _, ok := r.handlers[key]; ok {
		return fmt.Errorf("job %s/%s is already registered", appName, jobName)
	}
	r.handlers[key] = fn
	return nil
}

func (r *Registry) handler(appName string, jobName string) (dygo.JobFunc, bool) {
	if r == nil {
		return nil, false
	}
	fn, ok := r.handlers[appName+"\x00"+jobName]
	return fn, ok
}

type registryAdapter struct {
	registry *Registry
}

func (r registryAdapter) RegisterJob(appName string, jobName string, fn dygo.JobFunc) error {
	return r.registry.RegisterJob(appName, jobName, fn)
}

// NewWorkerID returns a readable process-scoped worker identifier.
func NewWorkerID() (string, error) {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "localhost"
	}
	suffix, err := randomSuffix()
	if err != nil {
		return "", err
	}
	return host + ":" + strconv.Itoa(os.Getpid()) + ":" + suffix, nil
}

// Run starts the worker.
func (w Worker) Run(ctx context.Context, options Options) (Result, error) {
	if ctx == nil {
		return Result{}, fmt.Errorf("context is required")
	}
	if len(options.Queues) == 0 {
		return Result{}, fmt.Errorf("worker requires at least one queue")
	}
	for _, queue := range options.Queues {
		if strings.TrimSpace(queue.Name) == "" {
			return Result{}, fmt.Errorf("worker queue name is required")
		}
		if queue.Concurrency < 1 {
			return Result{}, fmt.Errorf("worker queue %q concurrency must be greater than 0", queue.Name)
		}
	}
	if options.RetentionDays < 0 || options.RetentionDays > 36500 {
		return Result{}, fmt.Errorf("retention days must be between 0 and 36500")
	}
	options = normalizeOptions(options)
	if options.RetentionDays > 0 {
		w.pruneTerminal(ctx, options)
	}
	if options.Once {
		return w.runOnce(ctx, options)
	}
	return w.runContinuous(ctx, options)
}

func (w Worker) runOnce(ctx context.Context, options Options) (Result, error) {
	var total Result
	for _, queue := range options.Queues {
		result, err := w.runQueueBatch(ctx, queue, options)
		total.add(result)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (w Worker) runContinuous(ctx context.Context, options Options) (Result, error) {
	var total safeResult
	errs := make(chan error, len(options.Queues))
	var wg sync.WaitGroup
	var listenerWG sync.WaitGroup
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if options.RetentionDays > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(retentionInterval)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					w.pruneTerminal(runCtx, options)
				}
			}
		}()
	}
	wakeups := newQueueWakeups(options.Queues)
	defer wakeups.close()
	if options.NotificationListener != nil && !options.PollOnly {
		listenerWG.Add(1)
		go func() {
			defer listenerWG.Done()
			w.runNotificationFanout(runCtx, options.NotificationListener, wakeups, options)
		}()
	}
	for _, queue := range options.Queues {
		queue := queue
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.runQueueLoop(runCtx, queue, options, &total, wakeups.channel(queue.Name), func(err error) {
				// Publish before cancellation so a sibling's cancellation cannot
				// replace the originating error while this queue drains.
				errs <- err
				cancel()
			})
		}()
	}

	select {
	case err := <-errs:
		cancel()
		wg.Wait()
		waitForGroup(&listenerWG, options.ShutdownTimeout)
		if err != nil && !errorsIsContext(err) {
			return total.snapshot(), err
		}
		return total.snapshot(), nil
	case <-ctx.Done():
		cancel()
		wg.Wait()
		waitForGroup(&listenerWG, options.ShutdownTimeout)
		return total.snapshot(), nil
	}
}

func (w Worker) pruneTerminal(ctx context.Context, options Options) {
	queueNames := make([]string, 0, len(options.Queues))
	for _, queue := range options.Queues {
		queueNames = append(queueNames, queue.Name)
	}
	cutoff := options.Now().Add(-time.Duration(options.RetentionDays) * 24 * time.Hour)
	count, err := w.Store.PruneTerminal(ctx, queueNames, cutoff, retentionBatchSize)
	if err != nil {
		if !errorsIsContext(err) {
			w.log("prune terminal job executions: %v", err)
		}
		return
	}
	if count > 0 {
		w.log("pruned %d terminal job executions", count)
	}
}

func (w Worker) runQueueLoop(ctx context.Context, queue Queue, options Options, total *safeResult, wakeup <-chan struct{}, reportExit func(error)) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	slots := make(chan struct{}, queue.Concurrency)
	var inFlight sync.WaitGroup
	errs := make(chan error, 1)
	slotReleased := make(chan struct{}, 1)
	active := newActiveExecutions()
	defer func() {
		reportExit(err)
		cancel()
		w.shutdownActiveExecutions(ctx, &inFlight, active, options)
	}()

	for {
		available := queue.Concurrency - len(slots)
		if available > 0 {
			now := options.Now()
			scheduled, err := w.Store.RunDueSchedules(ctx, []string{queue.Name}, options.WorkerID, now, available)
			if err != nil {
				return err
			}
			recovered, err := w.Store.RecoverExpired(ctx, now)
			if err != nil {
				return err
			}
			executions, err := w.Store.Claim(ctx, []string{queue.Name}, available, options.WorkerID, now)
			if err != nil {
				return err
			}
			total.add(Result{Recovered: recovered, Scheduled: scheduled, Claimed: len(executions)})
			for _, execution := range executions {
				execution := execution
				slots <- struct{}{}
				active.add(execution)
				inFlight.Add(1)
				go func() {
					defer inFlight.Done()
					defer func() {
						active.remove(execution.ID)
						<-slots
						signal(slotReleased)
					}()
					result, err := w.runExecution(ctx, execution, options)
					total.add(result)
					if err != nil {
						select {
						case errs <- err:
						default:
						}
					}
				}()
			}
		}
		waitFor := options.PollInterval
		if available > 0 {
			now := options.Now()
			next, err := w.Store.NextRunAfter(ctx, []string{queue.Name}, now)
			if err != nil {
				return err
			}
			waitFor = soonerDuration(waitFor, next, now)
			nextSchedule, err := w.Store.NextScheduleRunAt(ctx, []string{queue.Name}, now)
			if err != nil {
				return err
			}
			waitFor = soonerDuration(waitFor, nextSchedule, now)
		}
		timer := time.NewTimer(waitFor)
		select {
		case <-ctx.Done():
			stopTimer(timer)
			return ctx.Err()
		case err := <-errs:
			stopTimer(timer)
			return err
		case <-slotReleased:
			stopTimer(timer)
		case _, ok := <-wakeup:
			stopTimer(timer)
			if !ok {
				wakeup = nil
			}
		case <-timer.C:
		}
	}
}

func (w Worker) runNotificationFanout(ctx context.Context, listener NotificationListener, wakeups *queueWakeups, options Options) {
	defer listener.Close()
	defer wakeups.close()
	for {
		queue, err := listener.Wait(ctx)
		if err != nil {
			if !errorsIsContext(err) {
				w.log("job notifications unavailable; polling every %s: %v", options.PollInterval, err)
			}
			return
		}
		queue = strings.TrimSpace(queue)
		if queue == "" {
			wakeups.wakeAll()
			continue
		}
		wakeups.wake(queue)
	}
}

func (w Worker) runQueueBatch(ctx context.Context, queue Queue, options Options) (Result, error) {
	now := options.Now()
	scheduled, err := w.Store.RunDueSchedules(ctx, []string{queue.Name}, options.WorkerID, now, queue.Concurrency)
	if err != nil {
		return Result{}, err
	}
	recovered, err := w.Store.RecoverExpired(ctx, now)
	if err != nil {
		return Result{}, err
	}
	executions, err := w.Store.Claim(ctx, []string{queue.Name}, queue.Concurrency, options.WorkerID, now)
	if err != nil {
		return Result{Recovered: recovered, Scheduled: scheduled}, err
	}
	result := Result{Recovered: recovered, Scheduled: scheduled, Claimed: len(executions)}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for _, execution := range executions {
		execution := execution
		wg.Add(1)
		go func() {
			defer wg.Done()
			runResult, err := w.runExecution(ctx, execution, options)
			mu.Lock()
			result.add(runResult)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	return result, firstErr
}

func (w Worker) runExecution(ctx context.Context, execution jobstore.Execution, options Options) (Result, error) {
	fn, ok := w.Registry.handler(execution.AppName, execution.JobName)
	if !ok {
		message := fmt.Sprintf("missing job handler for %s/%s", execution.AppName, execution.JobName)
		w.log("%s execution %d", message, execution.ID)
		if err := w.Store.FailFinal(context.WithoutCancel(ctx), execution, message, options.Now()); err != nil {
			if errors.Is(err, jobstore.ErrClaimLost) {
				w.log("skipped stale failure for %s/%s execution %d attempt %d", execution.AppName, execution.JobName, execution.ID, execution.Attempts)
				return Result{}, nil
			}
			return Result{Failed: 1}, err
		}
		return Result{Failed: 1}, nil
	}

	w.log("running %s/%s execution %d attempt %d", execution.AppName, execution.JobName, execution.ID, execution.Attempts)
	finalizeCtx := w.withJobLogContext(context.WithoutCancel(ctx), execution)
	runCtx, cancel := context.WithTimeout(ctx, execution.Timeout)
	runCtx = w.withJobLogContext(runCtx, execution)
	defer cancel()
	records := dygodata.NewRecordData(w.Queryer, w.RecordHooks).WithAppScope(execution.AppName).AsSystem(fmt.Sprintf("job:%s/%s:%d", execution.AppName, execution.JobName, execution.ID))
	jobs := dygodata.NewJobData(w.Store)
	err := runJobHandler(fn, runCtx, dygo.JobExecution{
		ID:            execution.ID,
		AppName:       execution.AppName,
		JobName:       execution.JobName,
		Queue:         execution.Queue,
		Attempt:       execution.Attempts,
		MaxAttempts:   execution.MaxAttempts,
		Payload:       execution.Payload,
		Records:       records,
		Jobs:          jobs,
		Timeline:      dygodata.NewTimelineData(w.Queryer),
		Notifications: dygodata.NewNotificationData(records, jobs),
	})
	if err == nil && runCtx.Err() == context.DeadlineExceeded {
		err = context.DeadlineExceeded
	}
	var panicErr jobPanicError
	if errors.As(err, &panicErr) {
		dygo.Panic(finalizeCtx, "Job handler panic", panicErr,
			dygo.WithReference("core", "job-execution", execution.ID),
			dygo.WithMetadata("job", execution.JobName),
			dygo.WithMetadata("attempt", execution.Attempts),
		)
	}
	if err == nil {
		if err := w.Store.Complete(finalizeCtx, execution, nil, options.Now()); err != nil {
			if errors.Is(err, jobstore.ErrClaimLost) {
				w.log("skipped stale success for %s/%s execution %d attempt %d", execution.AppName, execution.JobName, execution.ID, execution.Attempts)
				return Result{}, nil
			}
			return Result{}, err
		}
		w.log("succeeded %s/%s execution %d", execution.AppName, execution.JobName, execution.ID)
		return Result{Succeeded: 1}, nil
	}
	message := strings.TrimSpace(err.Error())
	if runCtx.Err() == context.DeadlineExceeded {
		message = "timeout"
	}
	if failErr := w.Store.Fail(finalizeCtx, execution, message, options.Now()); failErr != nil {
		if errors.Is(failErr, jobstore.ErrClaimLost) {
			w.log("skipped stale failure for %s/%s execution %d attempt %d", execution.AppName, execution.JobName, execution.ID, execution.Attempts)
			return Result{}, nil
		}
		return Result{Failed: 1}, failErr
	}
	w.log("failed %s/%s execution %d: %s", execution.AppName, execution.JobName, execution.ID, message)
	return Result{Failed: 1}, nil
}

func (w Worker) withJobLogContext(ctx context.Context, execution jobstore.Execution) context.Context {
	if w.Queryer != nil {
		ctx = dygo.WithLogWriter(ctx, dygodata.NewLogData(w.Queryer))
	}
	return dygo.WithLogContext(ctx, dygo.LogContext{
		Source: dygo.SourceJob,
		App:    execution.AppName,
	})
}

func runJobHandler(fn dygo.JobFunc, ctx context.Context, execution dygo.JobExecution) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = jobPanicError{value: recovered}
		}
	}()
	return fn(ctx, execution)
}

type jobPanicError struct {
	value any
}

func (err jobPanicError) Error() string {
	return fmt.Sprintf("panic: %v", err.value)
}

func (w Worker) shutdownActiveExecutions(ctx context.Context, inFlight *sync.WaitGroup, active *activeExecutions, options Options) {
	if waitForGroup(inFlight, options.ShutdownTimeout) {
		return
	}
	expireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), options.ShutdownTimeout)
	defer cancel()
	for _, execution := range active.snapshot() {
		if err := w.Store.ExpireClaim(expireCtx, execution, options.Now()); err != nil && !errors.Is(err, jobstore.ErrClaimLost) {
			w.log("expire claim for %s/%s execution %d attempt %d: %v", execution.AppName, execution.JobName, execution.ID, execution.Attempts, err)
		}
	}
}

func (w Worker) log(format string, args ...any) {
	if w.Stderr == nil {
		return
	}
	_, _ = fmt.Fprintf(w.Stderr, "dygo worker: "+format+"\n", args...)
}

func normalizeOptions(options Options) Options {
	if strings.TrimSpace(options.WorkerID) == "" {
		if workerID, err := NewWorkerID(); err == nil {
			options.WorkerID = workerID
		} else {
			options.WorkerID = "localhost:" + strconv.Itoa(os.Getpid())
		}
	}
	if options.PollInterval <= 0 {
		options.PollInterval = DefaultPollInterval
	}
	if options.ShutdownTimeout <= 0 {
		options.ShutdownTimeout = defaultShutdownTimeout
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	return options
}

func handlerKey(appName string, jobName string) (string, error) {
	appName = strings.TrimSpace(appName)
	jobName = strings.TrimSpace(jobName)
	if appName == "" || jobName == "" {
		return "", fmt.Errorf("job app and name are required")
	}
	return appName + "\x00" + jobName, nil
}

func randomSuffix() (string, error) {
	return namegen.Random(6)
}

type safeResult struct {
	mu     sync.Mutex
	result Result
}

func (r *safeResult) add(result Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.result.add(result)
}

func (r *safeResult) snapshot() Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result
}

func (r *Result) add(other Result) {
	r.Recovered += other.Recovered
	r.Scheduled += other.Scheduled
	r.Claimed += other.Claimed
	r.Succeeded += other.Succeeded
	r.Failed += other.Failed
}

type activeExecutions struct {
	mu         sync.Mutex
	executions map[int64]jobstore.Execution
}

func newActiveExecutions() *activeExecutions {
	return &activeExecutions{executions: map[int64]jobstore.Execution{}}
}

func (a *activeExecutions) add(execution jobstore.Execution) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.executions[execution.ID] = execution
}

func (a *activeExecutions) remove(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.executions, id)
}

func (a *activeExecutions) snapshot() []jobstore.Execution {
	a.mu.Lock()
	defer a.mu.Unlock()
	executions := make([]jobstore.Execution, 0, len(a.executions))
	for _, execution := range a.executions {
		executions = append(executions, execution)
	}
	return executions
}

func waitForGroup(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func errorsIsContext(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func soonerDuration(fallback time.Duration, next *time.Time, now time.Time) time.Duration {
	if next == nil {
		return fallback
	}
	waitFor := next.Sub(now)
	if waitFor < 0 {
		waitFor = 0
	}
	if waitFor < fallback {
		return waitFor
	}
	return fallback
}

func stopTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

type queueWakeups struct {
	mu       sync.RWMutex
	channels map[string]chan struct{}
	closed   bool
}

func newQueueWakeups(queues []Queue) *queueWakeups {
	wakeups := &queueWakeups{channels: map[string]chan struct{}{}}
	for _, queue := range queues {
		if _, ok := wakeups.channels[queue.Name]; !ok {
			wakeups.channels[queue.Name] = make(chan struct{}, 1)
		}
	}
	return wakeups
}

func (w *queueWakeups) channel(queue string) <-chan struct{} {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.channels[queue]
}

func (w *queueWakeups) wake(queue string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}
	ch := w.channels[queue]
	if ch != nil {
		signal(ch)
	}
}

func (w *queueWakeups) wakeAll() {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}
	for _, ch := range w.channels {
		signal(ch)
	}
}

func (w *queueWakeups) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	for _, ch := range w.channels {
		close(ch)
	}
	w.closed = true
}

// HasJob reports whether the executing build contains a Job handler.
func (r *Registry) HasJob(appName, jobName string) bool {
	_, ok := r.handler(appName, jobName)
	return ok
}
