package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
	"github.com/argoproj/argo-workflows/v4/util/logging"
	"github.com/argoproj/argo-workflows/v4/workflow/common"
	wfexecutor "github.com/argoproj/argo-workflows/v4/workflow/executor"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/maindriver"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/osspecific"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/poolpod"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/poolpod/poolpodtest"
	"github.com/argoproj/argo-workflows/v4/workflow/executor/tracing"
)

// The loop becomes a child subreaper and reaps every child, so it runs in a
// process of its own, TestLoopHelper, which the tests start and signal as
// the kubelet would main. The tests play the worker.

const (
	// loopHelperRootEnv is the root of the helper's shared directories.
	loopHelperRootEnv = "GO_EMISSARY_LOOP_ROOT"
	// loopHelperReserveEnv is the helper's release reserve.
	loopHelperReserveEnv = "GO_EMISSARY_LOOP_RESERVE"
	// loopHelperSweepFailsEnv, when set, makes the helper's sweep fail, as
	// it does when a process SIGKILL can't end outlives the timeout.
	loopHelperSweepFailsEnv = "GO_EMISSARY_LOOP_SWEEP_FAILS"
	// loopWait bounds every wait for main.
	loopWait = 30 * time.Second
)

// TestLoopHelper isn't a test: it is main, started by the loop tests in a
// process of its own, as main.go runs it.
func TestLoopHelper(t *testing.T) {
	root := os.Getenv(loopHelperRootEnv)
	if root == "" {
		t.Skip("main for the loop tests, run by them in a process of its own")
	}
	os.Exit(loopHelper(root, os.Getenv(loopHelperReserveEnv), os.Getenv(loopHelperSweepFailsEnv) != ""))
}

func loopHelper(root, reserve string, sweepFails bool) int {
	releaseReserve, err := time.ParseDuration(reserve)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "bad release reserve:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(logging.TestContext(context.Background()), syscall.SIGTERM)
	defer stop()
	tracer, _, err := tracing.CreateDefaultTestTracing(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "tracing:", err)
		return 2
	}
	sweep := poolpod.Sweep
	if sweepFails {
		sweep = func(context.Context, time.Duration) error { return errors.New("1 processes still alive") }
	}
	workingDir, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "working directory:", err)
		return 2
	}
	err = runLoop(ctx, loopConfig{
		Base:           loopBase(root),
		ReleaseReserve: releaseReserve,
		Environ:        os.Environ(),
		Driver:         maindriver.Container{},
		Sweep:          sweep,
		Tracer:         tracer,
		WorkingDir:     workingDir,
	})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "loop failed:", err)
		return 1
	}
	return 0
}

func loopBase(root string) wfexecutor.TaskPaths {
	return wfexecutor.TaskPaths{
		VarRunArgo:     filepath.Join(root, "var/run/argo"),
		InputArtifacts: filepath.Join(root, "argo/inputs/artifacts"),
		Staging:        filepath.Join(root, "argo/staging"),
		Scratch:        filepath.Join(root, "tmp/argo"),
	}
}

// loopHarness is a pool pod for the loop tests: main is TestLoopHelper,
// and the test is the worker.
type loopHarness struct {
	t       *testing.T
	root    string
	base    wfexecutor.TaskPaths
	pool    poolpod.Pool
	reserve time.Duration
	// image stands for main's own filesystem, from its image: the paths
	// tasks read and write outside volumes.
	image string
	// out is where tasks leave what the test checks, beyond the loop's
	// reach, as on a volume.
	out string
	log string
	// sweepFails makes main's sweep fail (loopHelperSweepFailsEnv).
	sweepFails bool
	// workingDir, if set, is main's working directory, its container's
	// workingDir.
	workingDir string

	main   *exec.Cmd
	exited chan error
}

func newLoopHarness(t *testing.T) *loopHarness {
	t.Helper()
	root := t.TempDir()
	h := &loopHarness{
		t:       t,
		root:    root,
		base:    loopBase(root),
		reserve: 2 * time.Second,
		image:   filepath.Join(root, "image"),
		out:     filepath.Join(root, "out"),
		log:     filepath.Join(root, "main.log"),
	}
	h.pool = poolpod.NewPool(filepath.Join(h.base.VarRunArgo, poolpod.DirName))
	for _, dir := range []string{h.base.VarRunArgo, h.base.InputArtifacts, h.base.Staging, h.image, h.out} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	t.Cleanup(func() {
		if t.Failed() {
			if log, err := os.ReadFile(h.log); err == nil {
				t.Logf("main's log:\n%s", log)
			}
		}
	})
	return h
}

// start starts main, as the kubelet starts or restarts its container.
func (h *loopHarness) start() {
	h.t.Helper()
	log, err := os.OpenFile(h.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	require.NoError(h.t, err)
	defer func() { _ = log.Close() }()
	main := exec.CommandContext(h.t.Context(), os.Args[0], "-test.run=^TestLoopHelper$")
	main.Env = append(os.Environ(), loopHelperRootEnv+"="+h.root, loopHelperReserveEnv+"="+h.reserve.String())
	if h.sweepFails {
		main.Env = append(main.Env, loopHelperSweepFailsEnv+"=1")
	}
	main.Stdout, main.Stderr = log, log
	main.Dir = h.workingDir
	require.NoError(h.t, main.Start())
	exited := make(chan error, 1)
	go func() { exited <- main.Wait() }()
	h.main, h.exited = main, exited
	h.t.Cleanup(func() {
		_ = main.Process.Kill()
		h.t.Logf("main exited: %v", <-exited)
	})
}

// signal sends sig to main.
func (h *loopHarness) signal(sig syscall.Signal) {
	h.t.Helper()
	require.NoError(h.t, h.main.Process.Signal(sig))
}

// waitExit waits up to timeout for main to exit, and returns how it exited.
func (h *loopHarness) waitExit(timeout time.Duration) error {
	h.t.Helper()
	select {
	case err := <-h.exited:
		h.exited <- err
		return err
	case <-time.After(timeout):
		require.FailNow(h.t, "main didn't exit", "within %s", timeout)
		return nil
	}
}

// waitLog waits for main to log a line containing all of parts.
func (h *loopHarness) waitLog(parts ...string) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		log, err := os.ReadFile(h.log)
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(string(log), "\n") {
			if containsAll(line, parts) {
				return true
			}
		}
		return false
	}, loopWait, 20*time.Millisecond, "main never logged %q", parts)
}

func containsAll(s string, parts []string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func (h *loopHarness) paths(name string) wfexecutor.TaskPaths {
	h.t.Helper()
	paths, err := h.base.PoolTask(name)
	require.NoError(h.t, err)
	return paths
}

// spec is a task that runs script with sh, with the harness's directories
// in its env as IMAGE and OUT. main expands the script as the kubelet
// expands args, so a $$ for sh is written $$$$.
func (h *loopHarness) spec(name string, tmpl *wfv1.Template, script string) poolpod.TaskSpec {
	if tmpl == nil {
		tmpl = &wfv1.Template{}
	}
	return poolpod.TaskSpec{
		NodeID:   name,
		Template: tmpl,
		Command:  []string{"sh", "-c"},
		Args:     []string{script},
		Env:      []poolpod.EnvVar{{Name: "IMAGE", Value: h.image}, {Name: "OUT", Value: h.out}},
	}
}

// offer stages inputs for the task called name and offers it.
func (h *loopHarness) offer(name string, spec poolpod.TaskSpec, inputs map[string]string) poolpod.Task {
	h.t.Helper()
	paths := h.paths(name)
	for artifact, content := range inputs {
		poolpodtest.StageInput(h.t, paths.InputArtifacts, artifact, content)
	}
	return poolpodtest.Offer(h.t, h.pool, paths.VarRunArgo, spec)
}

func (h *loopHarness) wait(task poolpod.Task) poolpod.Status {
	h.t.Helper()
	return poolpodtest.WaitMain(h.t, task, loopWait)
}

// waitFile waits for a task to create path.
func (h *loopHarness) waitFile(path string) {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, loopWait, 10*time.Millisecond, "%s never appeared", path)
}

func readPid(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return pid
}

// gone reports whether pid has exited and been reaped.
func gone(pid int) bool {
	_, err := os.Stat("/proc/" + strconv.Itoa(pid))
	return errors.Is(err, fs.ErrNotExist)
}

func exited(code int) poolpod.Status {
	return poolpod.Status{State: poolpod.Exited, ExitCode: code}
}

// Two tasks back to back with the same paths: the second sees none of the
// first's inputs, outputs or processes, and each stages its own outputs.
func TestLoop_TasksBackToBackShareNothing(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	in := filepath.Join(h.image, "in", "data")
	out := filepath.Join(h.image, "out", "result")
	tmpl := &wfv1.Template{
		Inputs:  wfv1.Inputs{Artifacts: wfv1.Artifacts{{Name: "in", Path: in}}},
		Outputs: wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "out", ValueFrom: &wfv1.ValueFrom{Path: out}}}},
	}
	// Each task checks it starts clean: no output from before, its own
	// input, and no process the first started.
	script := func(name string) string {
		return `set -e
test ! -e "$IMAGE/out"
test "$(readlink "$IMAGE/in/data")" = "` + filepath.Join(h.paths(name).InputArtifacts, "in") + `"
if [ -s "$OUT/bg-one" ] && kill -0 "$(cat "$OUT/bg-one")" 2>/dev/null; then exit 11; fi
mkdir "$IMAGE/out"
cat "$IMAGE/in/data" > "$IMAGE/out/result"
sleep 300 > /dev/null 2>&1 &
echo $! > "$OUT/bg-` + name + `"
echo "ran ` + name + `"`
	}
	h.start()

	one := h.spec("one", tmpl, script("one"))
	one.IncludeScriptOutput = true
	first := h.offer("one", one, map[string]string{"in": "first"})
	require.Equal(t, exited(0), h.wait(first))
	staged, err := os.ReadFile(filepath.Join(h.paths("one").VarRunArgo, "outputs", "parameters", out))
	require.NoError(t, err)
	assert.Equal(t, "first", string(staged))
	stdout, err := os.ReadFile(filepath.Join(h.paths("one").ContainerDir(common.MainContainerName), "stdout"))
	require.NoError(t, err)
	assert.Equal(t, "ran one\n", string(stdout), "logs are captured in the task's own directory")
	assert.NoDirExists(t, filepath.Join(h.image, "in"), "the input link and the directory made for it are removed")
	assert.NoDirExists(t, filepath.Join(h.image, "out"), "the output and the directory the task made for it are removed")
	background := readPid(t, filepath.Join(h.out, "bg-one"))
	assert.Eventually(t, func() bool { return gone(background) }, loopWait, 20*time.Millisecond, "a background process outlived its task")

	second := h.offer("two", h.spec("two", tmpl, script("two")), map[string]string{"in": "second"})
	require.Equal(t, exited(0), h.wait(second))
	staged, err = os.ReadFile(filepath.Join(h.paths("two").VarRunArgo, "outputs", "parameters", out))
	require.NoError(t, err)
	assert.Equal(t, "second", string(staged))
}

// A task runs in main's working directory, which is made again, empty, when
// the worker's wipe of an emptyDir between tasks removed it.
func TestLoop_RunsTheTaskInMainsWorkingDirectory(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.workingDir = filepath.Join(h.image, "work", "job")
	require.NoError(t, os.MkdirAll(h.workingDir, 0o755))
	h.start()
	script := func(name string) string {
		return `set -e
test ! -e relative
pwd > "$OUT/pwd-` + name + `"
echo ` + name + ` > relative`
	}

	first := h.offer("one", h.spec("one", nil, script("one")), nil)
	require.Equal(t, exited(0), h.wait(first))
	// As the worker's wipe of an emptyDir mounted at $IMAGE/work removes it.
	require.NoError(t, os.RemoveAll(filepath.Join(h.image, "work")))
	second := h.offer("two", h.spec("two", nil, script("two")), nil)
	require.Equal(t, exited(0), h.wait(second))

	for _, name := range []string{"one", "two"} {
		pwd, err := os.ReadFile(filepath.Join(h.out, "pwd-"+name))
		require.NoError(t, err)
		assert.Equal(t, h.workingDir+"\n", string(pwd), name)
	}
	relative, err := os.ReadFile(filepath.Join(h.workingDir, "relative"))
	require.NoError(t, err)
	assert.Equal(t, "two\n", string(relative))
}

// An input or declared output path that exists in the image fails the task
// before it starts, and the image's file is left as it was.
func TestLoop_PathInTheImageFailsTheTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	existing := filepath.Join(h.image, "existing")
	require.NoError(t, os.WriteFile(existing, []byte("from the image"), 0o644))
	h.start()

	for name, tmpl := range map[string]*wfv1.Template{
		"input-artifact":   {Inputs: wfv1.Inputs{Artifacts: wfv1.Artifacts{{Name: "in", Path: existing}}}},
		"output-artifact":  {Outputs: wfv1.Outputs{Artifacts: wfv1.Artifacts{{Name: "out", Path: existing}}}},
		"output-parameter": {Outputs: wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "out", ValueFrom: &wfv1.ValueFrom{Path: existing}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			task := h.offer(name, h.spec(name, tmpl, `touch "$OUT/ran-`+name+`"`), map[string]string{"in": "staged"})
			s := h.wait(task)
			assert.Equal(t, poolpod.Exited, s.State)
			assert.Equal(t, loopExitCodeMainFailed, s.ExitCode)
			assert.Contains(t, s.Message, existing+" already exists in the container image")
			assert.NoFileExists(t, filepath.Join(h.out, "ran-"+name), "the task must not start")
			content, err := os.ReadFile(existing)
			require.NoError(t, err)
			assert.Equal(t, "from the image", string(content))
		})
	}
}

// A command found on the task's PATH can be an input artifact, which is
// linked into place before the command is looked up.
func TestLoop_CommandIsAnInputArtifact(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	bin := filepath.Join(h.image, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	tmpl := &wfv1.Template{Inputs: wfv1.Inputs{Artifacts: wfv1.Artifacts{{Name: "tool", Path: filepath.Join(bin, "tool")}}}}
	h.start()
	spec := h.spec("t", tmpl, "")
	spec.Command, spec.Args = []string{"tool"}, nil
	spec.Env = append(spec.Env, poolpod.EnvVar{Name: "PATH", Value: bin + string(os.PathListSeparator) + os.Getenv("PATH")})
	poolpodtest.StageInput(t, h.paths("t").InputArtifacts, "tool", "#!/bin/sh\ntouch \"$OUT/ran\"\n")
	require.NoError(t, os.Chmod(filepath.Join(h.paths("t").InputArtifacts, "tool"), 0o755))
	task := h.offer("t", spec, nil)
	require.Equal(t, exited(0), h.wait(task))
	assert.FileExists(t, filepath.Join(h.out, "ran"))
}

// The kubelet's SIGTERM doesn't stop a running task: main finishes it, then
// exits.
func TestLoop_SIGTERMDoesNotStopATask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	task := h.offer("t", h.spec("t", nil, `touch "$OUT/started"; sleep 2; touch "$OUT/finished"`), nil)
	h.waitFile(filepath.Join(h.out, "started"))

	h.signal(syscall.SIGTERM)

	require.Equal(t, exited(0), h.wait(task))
	assert.FileExists(t, filepath.Join(h.out, "finished"))
	require.NoError(t, h.waitExit(loopWait), "with the task done, main exits")
}

// A task main takes as SIGTERM lands is run, not abandoned: the worker
// would see main as having died in it.
func TestLoop_TakeAfterSIGTERMRunsTheTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	require.NoError(t, h.pool.Init())
	task := h.offer("t", h.spec("t", nil, `true`), nil)
	ctx, cancel := context.WithCancel(logging.TestContext(t.Context()))
	cancel()

	run, err := take(ctx, task)
	require.NoError(t, err)
	require.NotNil(t, run, "main must run the task it took")
	require.NoError(t, run.Finish(0, ""))
	assert.Equal(t, exited(0), h.wait(task))
}

// Each task's command runs under a span of its own, a child of the task's
// trace context.
func TestLoop_TracesTheTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	const (
		traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		parent  = "00f067aa0ba902b7"
	)
	spec := h.spec("traced", nil, `echo "$TRACEPARENT" > "$OUT/traceparent"`)
	spec.Env = append(spec.Env, poolpod.EnvVar{Name: "TRACEPARENT", Value: "00-" + traceID + "-" + parent + "-01"})
	task := h.offer("traced", spec, nil)
	require.Equal(t, exited(0), h.wait(task))
	got, err := os.ReadFile(filepath.Join(h.out, "traceparent"))
	require.NoError(t, err)
	fields := strings.Split(strings.TrimSpace(string(got)), "-")
	require.Len(t, fields, 4, "TRACEPARENT %q", got)
	assert.Equal(t, traceID, fields[1], "the task's trace")
	assert.NotEqual(t, parent, fields[2], "the command's parent is main's span, not the task's")
}

// stop stops a running task: SIGTERM, then SIGKILL after half the release
// reserve for what ignores it. main then takes the next task.
func TestLoop_StopKillsTheTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()

	t.Run("SIGTERM", func(t *testing.T) {
		task := h.offer("term", h.spec("term", nil, `touch "$OUT/term"; exec sleep 300`), nil)
		h.waitFile(filepath.Join(h.out, "term"))
		_, err := task.Stop(poolpod.StopInterrupt)
		require.NoError(t, err)
		assert.Equal(t, exited(128+int(syscall.SIGTERM)), h.wait(task))
	})
	t.Run("SIGKILL", func(t *testing.T) {
		task := h.offer("kill", h.spec("kill", nil, `trap "" TERM; touch "$OUT/kill"; sleep 300; true`), nil)
		h.waitFile(filepath.Join(h.out, "kill"))
		stopped := time.Now()
		_, err := task.Stop(poolpod.StopDeadline)
		require.NoError(t, err)
		assert.Equal(t, exited(128+int(syscall.SIGKILL)), h.wait(task))
		assert.GreaterOrEqual(t, time.Since(stopped), h.reserve/2, "SIGKILL only after half the release reserve")
	})
}

// A stop main can't carry out makes it exit rather than let the task run on:
// the worker sees main die in the task.
func TestLoop_ExitsWhenItCannotStopATask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.sweepFails = true
	h.start()
	pidFile := filepath.Join(h.out, "pid")
	task := h.offer("t", h.spec("t", nil, `echo $$$$ > "$OUT/pid.tmp"; mv "$OUT/pid.tmp" "$OUT/pid"; exec sleep 300`), nil)
	h.waitFile(pidFile)
	// In a pod, the container's processes die with main.
	command := readPid(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(command, syscall.SIGKILL) })

	_, err := task.Stop(poolpod.StopInterrupt)
	require.NoError(t, err)
	require.Error(t, h.waitExit(loopWait), "main exits")
	assert.Equal(t, poolpod.Status{State: poolpod.Died}, h.wait(task))
	h.waitLog("main can't stop the task")
}

// A task whose processes main couldn't all kill fails, even with no outputs
// left unstaged, and main exits rather than run another.
func TestLoop_FailsATaskWhoseProcessOutlivesIt(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.sweepFails = true
	h.start()
	task := h.offer("t", h.spec("t", nil, `true`), nil)

	s := h.wait(task)
	assert.Equal(t, poolpod.Exited, s.State)
	assert.Equal(t, loopExitCodeMainFailed, s.ExitCode)
	assert.Contains(t, s.Message, "still running")
	require.Error(t, h.waitExit(loopWait))
}

// A task the worker stopped before main took it never starts.
func TestLoop_StoppedBeforeItStarts(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	task := poolpodtest.Prepare(t, h.paths("t").VarRunArgo, h.spec("t", nil, `touch "$OUT/ran"`))
	_, err := task.Stop(poolpod.StopRelease)
	require.NoError(t, err)
	require.NoError(t, h.pool.Offer(task))

	assert.Equal(t, exited(loopExitCodeStopped), h.wait(task))
	assert.NoFileExists(t, filepath.Join(h.out, "ran"))
}

// A restarted main finds the task its predecessor died in taken, and never
// runs it again.
func TestLoop_RestartDoesNotRerunATakenTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	// Written whole, by a rename, so the test never reads it part-written.
	task := h.offer("t", h.spec("t", nil, `echo run >> "$OUT/runs"; echo $$$$ > "$OUT/pid.tmp"; mv "$OUT/pid.tmp" "$OUT/pid"; exec sleep 300`), nil)
	poolpodtest.WaitRunning(t, task, loopWait)
	h.waitFile(filepath.Join(h.out, "pid"))
	// In a pod, the container's processes die with it.
	orphan := readPid(t, filepath.Join(h.out, "pid"))
	t.Cleanup(func() { _ = syscall.Kill(orphan, syscall.SIGKILL) })

	h.signal(syscall.SIGKILL)
	require.Error(t, h.waitExit(loopWait))
	require.NoError(t, syscall.Kill(orphan, syscall.SIGKILL))
	require.Equal(t, poolpod.Status{State: poolpod.Died}, h.wait(task))

	h.start()
	h.waitLog("skipping task", task.Dir())
	next := h.offer("next", h.spec("next", nil, `true`), nil)
	require.Equal(t, exited(0), h.wait(next))

	runs, err := os.ReadFile(filepath.Join(h.out, "runs"))
	require.NoError(t, err)
	assert.Equal(t, "run\n", string(runs))
	s, err := task.Status()
	require.NoError(t, err)
	assert.Equal(t, poolpod.Status{State: poolpod.Died}, s)
}

// A process a task daemonises in a session of its own is gone before the
// next task starts.
func TestLoop_DaemonDoesNotOutliveItsTask(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("needs setsid")
	}
	h := newLoopHarness(t)
	h.start()
	daemonPid := filepath.Join(h.out, "daemon")
	// Before the task starts the daemon, so a failure below doesn't leave
	// it running: killing main doesn't reach a process in its own session.
	t.Cleanup(func() {
		if data, err := os.ReadFile(daemonPid); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	task := h.offer("daemon", h.spec("daemon", nil, `setsid sh -c 'echo $$$$ > "$OUT/daemon.tmp"; mv "$OUT/daemon.tmp" "$OUT/daemon"; exec sleep 300' > /dev/null 2>&1 &
while [ ! -s "$OUT/daemon" ]; do sleep 0.05; done`), nil)
	require.Equal(t, exited(0), h.wait(task))
	daemon := readPid(t, daemonPid)

	next := h.offer("next", h.spec("next", nil, `! kill -0 "$(cat "$OUT/daemon")" 2>/dev/null`), nil)
	assert.Equal(t, exited(0), h.wait(next), "the daemon was still running when the next task started")
	assert.True(t, gone(daemon))
}

// main holds its liveness lock from when it starts taking tasks until it
// exits, so the worker claims tasks only while main can run them, and with
// no task taken SIGTERM makes it exit at once.
func TestLoop_HoldsMainsLockWhileUp(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	up, err := h.pool.MainUp()
	require.NoError(t, err)
	require.False(t, up)
	h.start()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, h.pool.WaitMainUp(ctx))

	h.signal(syscall.SIGTERM)

	require.NoError(t, h.waitExit(5*time.Second))
	up, err = h.pool.MainUp()
	require.NoError(t, err)
	assert.False(t, up)
}

// A task the worker withdrew before main took it is skipped, its lock
// released, and main takes the next.
func TestLoop_SkipsAWithdrawnTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	task := poolpodtest.Prepare(t, h.paths("withdrawn").VarRunArgo, h.spec("withdrawn", nil, `touch "$OUT/ran"`))
	withdrew, err := task.Withdraw()
	require.NoError(t, err)
	require.True(t, withdrew)
	require.NoError(t, h.pool.Offer(task))
	h.waitLog("skipping task", task.Dir(), poolpod.ErrWithdrawn.Error())

	held, err := osspecific.LockHeld(filepath.Join(task.Dir(), poolpod.LockFile))
	require.NoError(t, err)
	assert.False(t, held)
	next := h.offer("next", h.spec("next", nil, `true`), nil)
	require.Equal(t, exited(0), h.wait(next))
	assert.NoFileExists(t, filepath.Join(h.out, "ran"))
	assert.Equal(t, poolpod.Status{State: poolpod.Withdrawn}, poolpodtest.WaitMain(t, task, loopWait))
}

// The task's env is expanded as the kubelet expands a container's, over
// main's own.
func TestLoop_ExpandsTheTaskEnv(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	spec := h.spec("env", nil, `echo "$(GREETING) $GREETING" > "$OUT/env"`)
	spec.Env = append(spec.Env, poolpod.EnvVar{Name: "GREETING", Value: "hello from $(" + loopHelperRootEnv + ")"})
	task := h.offer("env", spec, nil)
	require.Equal(t, exited(0), h.wait(task))
	got, err := os.ReadFile(filepath.Join(h.out, "env"))
	require.NoError(t, err)
	want := "hello from " + h.root
	assert.Equal(t, want+" "+want+"\n", string(got))
}

// A task main can't run fails with main's reason, and never with exit code
// 0.
func TestLoop_TaskMainCannotRun(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	spec := h.spec("missing", nil, "")
	spec.Command, spec.Args = []string{"/no/such/command"}, nil
	task := h.offer("missing", spec, nil)
	s := h.wait(task)
	assert.Equal(t, poolpod.Exited, s.State)
	assert.Equal(t, loopExitCodeMainFailed, s.ExitCode)
	assert.Contains(t, s.Message, "/no/such/command")
}

// executable writes an executable file at dir/name.
func executable(t *testing.T, dir, name string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	return path
}

func TestOnTaskPath(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "first")
	last := filepath.Join(root, "last")
	executable(t, first, "tool")
	want := executable(t, last, "tool")
	notExecutable := filepath.Join(root, "not-executable")
	require.NoError(t, os.MkdirAll(notExecutable, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(notExecutable, "tool"), []byte("#!/bin/sh\n"), 0o644))
	directory := filepath.Join(root, "directory")
	require.NoError(t, os.MkdirAll(filepath.Join(directory, "tool"), 0o755))
	// A relative PATH entry would be found from main's working directory.
	t.Chdir(root)
	executable(t, filepath.Join(root, "relative"), "tool")

	for _, tc := range []struct {
		name    string
		command []string
		env     []string
		want    []string
	}{
		{"LastPATHWins", []string{"tool", "arg"}, []string{"PATH=" + first, "FOO=bar", "PATH=" + last}, []string{want, "arg"}},
		{"SkipsRelativeEntries", []string{"tool"}, []string{"PATH=relative:" + last}, []string{want}},
		{"SkipsWhatIsNotAnExecutableFile", []string{"tool"}, []string{"PATH=" + notExecutable + ":" + directory + ":" + last}, []string{want}},
		{"LeavesAPath", []string{"./tool", "arg"}, []string{"PATH=" + last}, []string{"./tool", "arg"}},
		{"LeavesAnAbsolutePath", []string{"/bin/sh"}, []string{"PATH=" + last}, []string{"/bin/sh"}},
		{"NoCommand", nil, []string{"PATH=" + last}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := onTaskPath(tc.command, tc.env)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	// Owned by this user, so its owner bits, which have no execute bit,
	// apply rather than its group's.
	t.Run("SkipsWhatThisUserCannotExecute", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root may execute a file with any execute bit set")
		}
		noAccess := filepath.Join(root, "no-access")
		require.NoError(t, os.MkdirAll(noAccess, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(noAccess, "tool"), []byte("#!/bin/sh\n"), 0o070))
		require.NoError(t, os.Chmod(filepath.Join(noAccess, "tool"), 0o070))
		got, err := onTaskPath([]string{"tool"}, []string{"PATH=" + noAccess + ":" + last})
		require.NoError(t, err)
		assert.Equal(t, []string{want}, got)
	})

	t.Run("NotFound", func(t *testing.T) {
		path := "relative:" + notExecutable + ":" + directory
		_, err := onTaskPath([]string{"tool"}, []string{"PATH=" + last, "PATH=" + path})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"tool"`)
		assert.Contains(t, err.Error(), strconv.Quote(path))
	})
}

// A bare command is found on the PATH in the task's env, as the container
// runtime finds a container's, not on main's.
func TestLoop_FindsTheCommandOnTheTasksPATH(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	bin := filepath.Join(h.root, "bin")
	require.NoError(t, os.MkdirAll(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "greet"), []byte("#!/bin/sh\necho hello > \"$OUT/greeted\"\n"), 0o755))
	h.start()
	spec := h.spec("path", nil, "")
	spec.Command, spec.Args = []string{"greet"}, nil
	spec.Env = append(spec.Env, poolpod.EnvVar{Name: "PATH", Value: bin + string(os.PathListSeparator) + os.Getenv("PATH")})
	task := h.offer("path", spec, nil)
	require.Equal(t, exited(0), h.wait(task))
	got, err := os.ReadFile(filepath.Join(h.out, "greeted"))
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))
}

// recordingStager records what it is given to stage.
type recordingStager struct {
	staged []maindriver.Output
	err    error
}

func (s *recordingStager) Stage(_ context.Context, _ string, out maindriver.Output) error {
	s.staged = append(s.staged, out)
	return s.err
}

func TestSweptStager(t *testing.T) {
	ctx := logging.TestContext(t.Context())
	out := maindriver.Output{Kind: maindriver.OutputParameter, Name: "out", Path: "/out"}

	t.Run("Swept", func(t *testing.T) {
		stageErr := errors.New("stage failed")
		inner := &recordingStager{err: stageErr}
		var sweepErr error
		require.ErrorIs(t, sweptStager{OutputStager: inner, sweepErr: &sweepErr}.Stage(ctx, "node", out), stageErr)
		assert.Equal(t, []maindriver.Output{out}, inner.staged)
	})
	t.Run("StillRunning", func(t *testing.T) {
		inner := &recordingStager{}
		sweepErr := errors.New("1 processes still alive")
		err := sweptStager{OutputStager: inner, sweepErr: &sweepErr}.Stage(ctx, "node", out)
		require.ErrorIs(t, err, sweepErr)
		assert.Contains(t, err.Error(), "not staged")
		assert.Empty(t, inner.staged, "a process may still be writing the output")
	})
}

// An input artifact at a declared output's path is the output's starting
// point: the task modifies it in place, and the modified file is staged.
func TestLoop_InputAtAnOutputsPath(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	data := filepath.Join(h.image, "data")
	tmpl := &wfv1.Template{
		Inputs: wfv1.Inputs{Artifacts: wfv1.Artifacts{{Name: "in", Path: data}}},
		Outputs: wfv1.Outputs{
			Parameters: []wfv1.Parameter{{Name: "out", ValueFrom: &wfv1.ValueFrom{Path: data}}},
			Artifacts:  wfv1.Artifacts{{Name: "out", Path: data}},
		},
	}
	h.start()
	task := h.offer("t", h.spec("t", tmpl, `set -e
v="$(cat "$IMAGE/data")"
rm "$IMAGE/data"
printf '%s modified' "$v" > "$IMAGE/data"`), map[string]string{"in": "input"})
	require.Equal(t, exited(0), h.wait(task))
	staged, err := os.ReadFile(filepath.Join(h.paths("t").VarRunArgo, "outputs", "parameters", data))
	require.NoError(t, err)
	assert.Equal(t, "input modified", string(staged))
	assert.FileExists(t, filepath.Join(h.paths("t").VarRunArgo, "outputs", "artifacts", data+".tgz"))
	assert.NoFileExists(t, data)
}

// A template's volume mount is a volume to the task's isolation: an output
// path on it may already exist, and what the task writes there stays.
func TestLoop_OutputsOnAVolumeAreLeft(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	volume := filepath.Join(h.root, "volume")
	existing := filepath.Join(volume, "existing")
	require.NoError(t, os.MkdirAll(volume, 0o755))
	require.NoError(t, os.WriteFile(existing, []byte("from an earlier task"), 0o644))
	result := filepath.Join(volume, "result")
	tmpl := &wfv1.Template{
		Container: &corev1.Container{VolumeMounts: []corev1.VolumeMount{{Name: "volume", MountPath: volume}}},
		Outputs: wfv1.Outputs{
			Parameters: []wfv1.Parameter{{Name: "result", ValueFrom: &wfv1.ValueFrom{Path: result}}},
			Artifacts:  wfv1.Artifacts{{Name: "existing", Path: existing}},
		},
	}
	h.start()
	task := h.offer("t", h.spec("t", tmpl, `echo done > "`+result+`"`), nil)
	require.Equal(t, exited(0), h.wait(task))
	got, err := os.ReadFile(result)
	require.NoError(t, err)
	assert.Equal(t, "done\n", string(got))
	got, err = os.ReadFile(existing)
	require.NoError(t, err)
	assert.Equal(t, "from an earlier task", string(got))
}

// A command that exits 0 but whose outputs main can't stage fails the task,
// with main's reason.
func TestLoop_UnstagedOutputFailsTheTask(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	out := filepath.Join(h.image, "out")
	tmpl := &wfv1.Template{Outputs: wfv1.Outputs{Parameters: []wfv1.Parameter{{Name: "out", ValueFrom: &wfv1.ValueFrom{Path: out}}}}}
	h.start()
	// A parameter can't be read from a directory.
	task := h.offer("t", h.spec("t", tmpl, `mkdir "$IMAGE/out"`), nil)
	s := h.wait(task)
	assert.Equal(t, poolpod.Exited, s.State)
	assert.Equal(t, loopExitCodeMainFailed, s.ExitCode)
	assert.Contains(t, s.Message, out)
}

// A task whose directory isn't in the pool directory fails before it starts.
func TestLoop_TaskOutsideThePoolDirectoryFails(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	require.NoError(t, h.pool.Init())
	h.start()
	task := poolpodtest.Offer(t, h.pool, filepath.Join(h.root, "elsewhere", "t"), h.spec("t", nil, `touch "$OUT/ran"`))
	s := h.wait(task)
	assert.Equal(t, poolpod.Exited, s.State)
	assert.Equal(t, loopExitCodeMainFailed, s.ExitCode)
	assert.Contains(t, s.Message, "is not in the pool directory")
	assert.NoFileExists(t, filepath.Join(h.out, "ran"))
}

// An optional input artifact the worker didn't stage is not linked, and the
// task runs without it.
func TestLoop_SkipsAnOptionalInputNotStaged(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	tmpl := &wfv1.Template{Inputs: wfv1.Inputs{Artifacts: wfv1.Artifacts{{Name: "optional", Path: filepath.Join(h.image, "optional"), Optional: true}}}}
	h.start()
	task := h.offer("t", h.spec("t", tmpl, `test ! -e "$IMAGE/optional"`), nil)
	assert.Equal(t, exited(0), h.wait(task))
}

// An argument too long for exec is offloaded into the task's own directory,
// which the worker removes after the task, not /tmp, where it would outlive
// it.
func TestLoop_OffloadsLargeArgsIntoTheTaskDirectory(t *testing.T) {
	t.Parallel()
	h := newLoopHarness(t)
	h.start()
	large := strings.Repeat("x", common.MaxEnvVarLen+1)
	spec := h.spec("t", nil, `printf %s "$1" > "$OUT/arg"`)
	spec.Args = append(spec.Args, "sh", large)
	task := h.offer("t", spec, nil)
	require.Equal(t, exited(0), h.wait(task))
	arg, err := os.ReadFile(filepath.Join(h.out, "arg"))
	require.NoError(t, err)
	file, ok := strings.CutPrefix(string(arg), "@")
	require.True(t, ok, "the argument is offloaded: %.40q", arg)
	assert.Equal(t, h.paths("t").VarRunArgo, filepath.Dir(file))
	offloaded, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, large, string(offloaded))
}

// The loop's tasks come from its worker: a command on its command line is
// refused.
func TestEmissaryLoop_RefusesACommand(t *testing.T) {
	// Were the command not refused, the loop would fail at once here.
	t.Setenv(common.EnvVarReleaseReserveSeconds, "")
	cmd := NewEmissaryCommand()
	cmd.SetArgs([]string{"--loop", "--", "sh", "-c", "true"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.ExecuteContext(logging.TestContext(t.Context()))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "takes no command")
}
