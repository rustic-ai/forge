package e2e

// End-to-end scenarios for docs/rfc/agent-state-authority.md ("End-to-end scenarios"). Each one
// runs real Forge servers and nodes as processes, real Python agents (the guild manager, an echo
// agent and the user's proxy) and a real chat over Forge's sockets, then does to them what
// happens in the field: a laptop sleeps, a node's machine pauses or dies, a network cuts, a
// server restarts or a leader replica dies. Each checks only what a user or an operator sees:
//
//   - the chat answers a message exactly once;
//   - how many copies of each agent run, counted from the operating system's processes, not from
//     Forge's own records;
//   - whether the chat shows a failure;
//   - whether a running agent was restarted.
//
// They are skipped unless FORGE_E2E_AUTHORITY=1. Scenarios with several server replicas also
// need FORGE_E2E_POSTGRES_URL, a database the test may create databases in. FORGE_E2E_BACKEND
// picks "redis" or "nats" (default: both).

import (
	"bufio"
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

const (
	authLaunchTimeout = 4 * time.Minute  // first launch prepares the Python environment
	authEchoTimeout   = 45 * time.Second // a running chat answers within this
	authDupGuard      = 8 * time.Second  // a second answer would arrive within this
	authNodeLeaseTTL  = 50 * time.Second // the design's NodeLeaseTTL
	authFenceBound    = 34 * time.Second // FenceTimeout + FenceKillBound + one fence check
	authFailoverBound = 21 * time.Second // the design's failover bound
	authReplaceBound  = authNodeLeaseTTL + 30*time.Second
	authPauseOverlap  = 5 * time.Second // a paused VM's copies may overlap this long on resume
)

// ---------------------------------------------------------------------------------------------
// The scenarios
// ---------------------------------------------------------------------------------------------

// S1. A laptop sleeps with a chat open: Forge, its node, its store and its agents all stop for
// three minutes, longer than every status lease. When it wakes, the chat answers, nothing was
// restarted and no failure shows (I-50).
func TestAuthority_S1_LaptopSleep(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthDesktop(t, backend)
		chat := c.launchChat(t)
		before := c.processGroups(t, chat.agents)

		c.pauseAll(t, 3*time.Minute)

		chat.reconnect(t, c)
		chat.say(t, "after sleep")
		c.requireSameProcesses(t, chat.agents, before)
		c.requireNoFailure(t, chat)
	})
}

// S2. The user presses Retry and reopens a chat that is running: nothing restarts, nothing fails.
func TestAuthority_S2_RetryAndReopenRunningChat(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthDesktop(t, backend)
		chat := c.launchChat(t)
		before := c.processGroups(t, chat.agents)

		c.retry(t, chat, "")
		c.relaunch(t, chat)
		time.Sleep(30 * time.Second)

		chat.say(t, "after retry")
		c.requireSameProcesses(t, chat.agents, before)
		c.requireNoFailure(t, chat)
	})
}

// S3. The user stops a chat: every agent ends within a minute and stays ended, and the stopped
// chat can't be relaunched by opening it.
func TestAuthority_S3_StoppedChatStaysStopped(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthDesktop(t, backend)
		chat := c.launchChat(t)

		c.stop(t, chat)
		c.requireEventually(t, time.Minute, "every agent ended", func() error {
			return c.noCopies(t, chat.agents)
		})
		c.relaunch(t, chat)
		time.Sleep(90 * time.Second)
		require.NoError(t, c.noCopies(t, chat.agents), "a stopped chat came back")
	})
}

// S4. The desktop server is killed with a chat running and started again: no agent of the earlier
// run survives, and opening the chat starts exactly one copy of each agent.
func TestAuthority_S4_DesktopKilledAndRestarted(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthDesktop(t, backend)
		chat := c.launchChat(t)
		before := c.processGroups(t, chat.agents)

		c.killServer(t, 0)
		c.startServer(t, 0)

		c.requireEventually(t, 30*time.Second, "the earlier run's agents ended", func() error {
			return c.noneOf(t, before)
		})
		c.relaunch(t, chat)
		chat.reconnect(t, c)
		chat.say(t, "after restart")
		c.requireOneCopyEach(t, chat.agents)
	})
}

// S5. A hosted node's machine pauses past its lease, as a VM does: its agents run again on the
// other node, the paused copies end as soon as it resumes, and the chat answers once.
func TestAuthority_S5_NodeMachinePaused(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		n := c.nodeRunning(t, chat.manager())
		watch := c.watchCopies(t, chat.agents, authPauseOverlap)

		c.pauseNode(t, n, authNodeLeaseTTL+40*time.Second)

		chat.reconnect(t, c)
		chat.say(t, "after node pause")
		c.requireOneCopyEach(t, chat.agents)
		watch.check(t)
		c.requireNoFailure(t, chat)
	})
}

// S6. A short pause: the node's last successful renewal, sent up to 5 s before the pause, is
// still within FenceTimeout on resume, so nothing is re-placed and nothing fails.
func TestAuthority_S6_ShortNodePause(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		n := c.nodeRunning(t, chat.manager())
		before := c.processGroups(t, chat.agents)

		c.pauseNode(t, n, 20*time.Second)
		time.Sleep(authReplaceBound)

		chat.say(t, "after short pause")
		c.requireSameProcesses(t, chat.agents, before)
		c.requireNoFailure(t, chat)
	})
}

// S7. A hosted node's machine dies with the guild manager on it: the manager and the other agents
// run again on the other node within the re-placement bound, and the chat answers once.
func TestAuthority_S7_NodeMachineDies(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		n := c.nodeRunning(t, chat.manager())
		watch := c.watchCopies(t, chat.agents, 0)

		c.crashNode(t, n)

		c.requireEventually(t, authReplaceBound, "every agent runs again", func() error {
			return c.oneCopyEach(t, chat.agents)
		})
		chat.reconnect(t, c)
		chat.say(t, "after node died")
		watch.check(t)
		c.requireNoFailure(t, chat)
	})
}

// S8. A hosted node loses its network to the store and the servers: it ends its own agents before
// they run anywhere else, they run again elsewhere, and after the network returns there is one
// copy of each.
func TestAuthority_S8_NodeCutOff(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		n := c.nodeRunning(t, chat.manager())
		watch := c.watchCopies(t, chat.agents, 0)

		c.cutNode(t, n)
		c.requireEventually(t, authFenceBound+5*time.Second, "the cut-off node ended its agents", func() error {
			return c.noCopiesOn(t, n, chat.agents)
		})
		c.requireEventually(t, authReplaceBound, "every agent runs again", func() error {
			return c.oneCopyEach(t, chat.agents)
		})
		c.healNode(t, n)
		time.Sleep(30 * time.Second)

		chat.reconnect(t, c)
		chat.say(t, "after cut")
		c.requireOneCopyEach(t, chat.agents)
		watch.check(t)
		c.requireNoFailure(t, chat)
	})
}

// S9. The user stops a chat while one of its nodes is cut off: once the network returns, that
// node's agents end and stay ended.
func TestAuthority_S9_StopDuringCut(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		n := c.nodeRunning(t, chat.manager())

		c.cutNode(t, n)
		time.Sleep(10 * time.Second)
		c.stop(t, chat)
		time.Sleep(20 * time.Second)
		c.healNode(t, n)

		c.requireEventually(t, 2*time.Minute, "every agent ended", func() error {
			return c.noCopies(t, chat.agents)
		})
		time.Sleep(90 * time.Second)
		require.NoError(t, c.noCopies(t, chat.agents), "a stopped chat came back")
	})
}

// S10. The only server stops for five minutes: no agent stops, and nothing is restarted when it
// returns.
func TestAuthority_S10_ServerOutage(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)
		before := c.processGroups(t, chat.agents)

		c.killServer(t, 0)
		time.Sleep(5 * time.Minute)
		require.NoError(t, c.allOf(t, before), "an agent stopped while the server was down")
		c.startServer(t, 0)
		time.Sleep(authReplaceBound)

		chat.reconnect(t, c)
		chat.say(t, "after server outage")
		c.requireSameProcesses(t, chat.agents, before)
		c.requireNoFailure(t, chat)
	})
}

// S11. The store stops for eight seconds: later, a node's death is still handled. Today one blip ends reconciliation until the server restarts.
func TestAuthority_S11_StoreBlipThenNodeDies(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 1)
		chat := c.launchChat(t)

		c.blipStore(t, 8*time.Second)
		time.Sleep(30 * time.Second)
		c.crashNode(t, c.nodeRunning(t, chat.manager()))

		c.requireEventually(t, authReplaceBound, "every agent runs again", func() error {
			return c.oneCopyEach(t, chat.agents)
		})
		chat.reconnect(t, c)
		chat.say(t, "after blip")
	})
}

// S12. With three server replicas, the leader dies: decisions resume within the failover bound, a
// node death during the failover is still handled, and nothing runs twice.
func TestAuthority_S12_LeaderDies(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 3)
		chat := c.launchChat(t)
		watch := c.watchCopies(t, chat.agents, 0)

		leader := c.leaderReplica(t)
		c.killServer(t, leader)
		c.crashNode(t, c.nodeRunning(t, chat.manager()))

		c.requireEventually(t, authFailoverBound+authReplaceBound, "every agent runs again", func() error {
			return c.oneCopyEach(t, chat.agents)
		})
		chat.reconnect(t, c)
		chat.say(t, "after failover")
		watch.check(t)
		c.requireNoFailure(t, chat)
	})
}

// S13. With three replicas, the leader pauses past its lease and resumes: it decides nothing more
// (no restart, no failure, no second copy), and the new leader carries on.
func TestAuthority_S13_LeaderPausedAndResumes(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 3)
		chat := c.launchChat(t)
		watch := c.watchCopies(t, chat.agents, 0)
		before := c.processGroups(t, chat.agents)

		c.pauseServer(t, c.leaderReplica(t), 40*time.Second)
		time.Sleep(authReplaceBound)

		chat.reconnect(t, c)
		chat.say(t, "after leader pause")
		c.requireSameProcesses(t, chat.agents, before)
		watch.check(t)
		c.requireNoFailure(t, chat)
	})
}

// S14. With three replicas, the user retries and reopens a running chat through each replica in
// turn: nothing restarts, nothing fails, one copy of each agent.
func TestAuthority_S14_RetryThroughEveryReplica(t *testing.T) {
	forEachAuthBackend(t, func(t *testing.T, backend string) {
		c := newAuthHosted(t, backend, 3)
		chat := c.launchChat(t)
		before := c.processGroups(t, chat.agents)

		for i := range c.servers {
			c.via = i
			c.retry(t, chat, "")
			c.relaunch(t, chat)
		}
		time.Sleep(30 * time.Second)

		chat.say(t, "after retries")
		c.requireSameProcesses(t, chat.agents, before)
		c.requireNoFailure(t, chat)
	})
}

// ---------------------------------------------------------------------------------------------
// Deployments
// ---------------------------------------------------------------------------------------------

type authServer struct {
	listen  string
	dataDir string
	// The desktop's embedded store address, kept across restarts as Studio's fixed default is:
	// a guild's stored messaging config names it.
	redisAddr string
	pid       int
	done      chan error
	out       *bytes.Buffer
}

type authNode struct {
	id         string
	dataDir    string
	pid        int
	done       chan error
	storeProxy *cutProxy
	httpProxy  *cutProxy
	out        *bytes.Buffer
}

type authCluster struct {
	t         *testing.T
	backend   string
	desktop   bool
	bin       string
	forgeRoot string
	storeAddr string // Redis address or NATS URL, as the servers use it
	storePID  int    // hosted: the store's process
	dbURL     string
	servers   []*authServer
	nodes     []*authNode
	via       int    // the replica the test's API calls go to
	guildID   string // the chat whose agents are counted
	client    *http.Client
	lb        *cutProxy // the replicas' load balancer, made on first use
}

func (c *authCluster) balancer(t *testing.T) *cutProxy {
	if c.lb == nil {
		targets := make([]string, len(c.servers))
		for i, s := range c.servers {
			targets[i] = s.listen
		}
		c.lb = newBalancingProxy(t, targets)
	}
	return c.lb
}

func forEachAuthBackend(t *testing.T, run func(t *testing.T, backend string)) {
	if os.Getenv("FORGE_E2E_AUTHORITY") != "1" {
		t.Skip("set FORGE_E2E_AUTHORITY=1 to run the agent state authority scenarios")
	}
	for _, b := range []string{"redis", "nats"} {
		if want := os.Getenv("FORGE_E2E_BACKEND"); want != "" && want != b {
			continue
		}
		t.Run(b, func(t *testing.T) { run(t, b) })
	}
}

func newAuthCluster(t *testing.T, backend string) *authCluster {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	c := &authCluster{
		t: t, backend: backend, bin: requireE2EForgeBin(t),
		forgeRoot: filepath.Clean(filepath.Join(cwd, "..", "..")),
		client:    &http.Client{Timeout: 30 * time.Second},
	}
	// Registered first, so it runs last: no agent of this deployment outlives the test, whatever
	// the scenario did to its servers and nodes.
	t.Cleanup(func() {
		if c.guildID == "" {
			return
		}
		signalGroups(c.allAgentGroups(t), syscall.SIGCONT)
		signalGroups(c.allAgentGroups(t), syscall.SIGKILL)
	})
	return c
}

// newAuthDesktop is Studio's deployment: one server with its built-in node and its store embedded
// in the same process (NATS, as Studio runs it; or miniredis, the Redis default).
func newAuthDesktop(t *testing.T, backend string) *authCluster {
	c := newAuthCluster(t, backend)
	c.desktop = true
	c.servers = []*authServer{{dataDir: t.TempDir()}}
	c.dbURL = "sqlite:///" + filepath.Join(t.TempDir(), "forge.db")
	c.startServer(t, 0)
	return c
}

// newAuthHosted is a hosted deployment: replicas behind one address, two standalone nodes, an
// external store, and Postgres when there is more than one replica.
func newAuthHosted(t *testing.T, backend string, replicas int) *authCluster {
	c := newAuthCluster(t, backend)
	c.startStore(t)
	if replicas > 1 {
		c.dbURL = authPostgresDatabase(t)
	} else {
		c.dbURL = "sqlite:///" + filepath.Join(t.TempDir(), "forge.db")
	}
	for i := 0; i < replicas; i++ {
		c.servers = append(c.servers, &authServer{dataDir: t.TempDir()})
		c.startServer(t, i)
	}
	for i := 0; i < 2; i++ {
		n := &authNode{id: fmt.Sprintf("node-%d", i), dataDir: realDir(t, t.TempDir())}
		c.nodes = append(c.nodes, n)
		c.startNode(t, n)
	}
	return c
}

// startStore runs a real redis-server or nats-server: their leases expire in real time (miniredis's
// never do), and the store can be paused for a blip.
func (c *authCluster) startStore(t *testing.T) {
	addr, err := reserveLocalAddr()
	require.NoError(t, err)
	host, port, _ := net.SplitHostPort(addr)
	var cmd *exec.Cmd
	if c.backend == "nats" {
		bin, err := exec.LookPath("nats-server")
		if err != nil {
			t.Skip("hosted NATS scenarios need nats-server on PATH")
		}
		cmd = exec.Command(bin, "-a", host, "-p", port, "-js", "-sd", t.TempDir())
		c.storeAddr = "nats://" + addr
	} else {
		bin, err := exec.LookPath("redis-server")
		if err != nil {
			t.Skip("hosted Redis scenarios need redis-server on PATH")
		}
		cmd = exec.Command(bin, "--bind", host, "--port", port, "--save", "", "--appendonly", "no")
		c.storeAddr = addr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	c.storePID = cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-c.storePID, syscall.SIGCONT)
		_ = syscall.Kill(-c.storePID, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	require.NoError(t, waitFor(10*time.Second, 100*time.Millisecond, func() error {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return err
		}
		return conn.Close()
	}), "store did not start")
}

// realDir resolves symlinks (macOS's /var is /private/var), so it compares with the paths lsof
// reports.
func realDir(t *testing.T, dir string) string {
	real, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return real
}

func authPostgresDatabase(t *testing.T) string {
	base := os.Getenv("FORGE_E2E_POSTGRES_URL")
	if base == "" {
		t.Skip("set FORGE_E2E_POSTGRES_URL for scenarios with several server replicas")
	}
	db, err := sql.Open("pgx", base)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	name := fmt.Sprintf("forge_e2e_%d", time.Now().UnixNano())
	_, err = db.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() {
		admin, err := sql.Open("pgx", base)
		if err == nil {
			_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
			_ = admin.Close()
		}
	})
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

func (c *authCluster) env() []string {
	env := append(os.Environ(),
		"FORGE_AGENT_REGISTRY="+filepath.Join(c.forgeRoot, "forge-go", "conf", "forge-agent-registry.yaml"),
		"FORGE_PYTHON_PKG="+filepath.Join(c.forgeRoot, "forge-python"),
		"FORGE_ENABLE_PUBLIC_API=true",
		"FORGE_ENABLE_UI_API=true",
		"FORGE_IDENTITY_MODE=local",
		"FORGE_QUOTA_MODE=local",
		"FORGE_LOCAL_USER_ID="+defaultUserID,
		"FORGE_LOCAL_USER_NAME="+defaultUserName,
		"FORGE_LOCAL_ORGANIZATION_ID="+defaultOrganizationID,
		"FORGE_LOCAL_ORGANIZATION_NAME=Local E2E",
		"PYTHONUNBUFFERED=1",
	)
	if c.backend == "nats" {
		extra := "rusticai-nats"
		if existing := strings.TrimSpace(os.Getenv("FORGE_EXTRA_DEPS")); existing != "" {
			extra = existing + "," + extra
		}
		env = append(env, "FORGE_EXTRA_DEPS="+extra)
	}
	return env
}

func (c *authCluster) storeFlags(addr string) []string {
	if c.backend == "nats" {
		return []string{"--nats", addr}
	}
	return []string{"--redis", addr}
}

func (c *authCluster) startServer(t *testing.T, i int) {
	s := c.servers[i]
	if s.listen == "" {
		addr, err := reserveLocalAddr()
		require.NoError(t, err)
		s.listen = addr
	}
	args := []string{"server", "--listen", s.listen, "--db", c.dbURL, "--data-dir", s.dataDir}
	if c.desktop {
		if s.redisAddr == "" {
			addr, err := reserveLocalAddr()
			require.NoError(t, err)
			s.redisAddr = addr
		}
		args = append(args, "--embedded-redis-addr", s.redisAddr,
			"--with-client", "--client-node-id", "desktop-node", "--client-metrics-addr", "127.0.0.1:0",
			"--client-default-supervisor", "process", "--client-dependency-prewarm", "guild",
			"--client-attach-process-tree")
		if c.backend == "nats" {
			// Studio's deployment: NATS embedded in the server process, paused with it.
			args = append(args, "--backend", "nats")
		}
	} else {
		args = append(args, c.storeFlags(c.storeAddr)...)
		if c.backend == "nats" {
			// A NATS deployment's server: without it the server keeps the Redis backend and boots
			// an embedded Redis on 127.0.0.1:6379, which a second replica on this machine can't bind.
			args = append(args, "--backend", "nats")
		}
	}
	args = append(args, "--uv-python", "3.13.13")
	s.out = &bytes.Buffer{}
	s.pid, s.done = c.spawn(t, args, s.out)
	c.waitReady(t, "http://"+s.listen)
	if c.desktop {
		c.waitNode(t, "desktop-node")
	}
}

func (c *authCluster) startNode(t *testing.T, n *authNode) {
	if n.storeProxy == nil {
		n.storeProxy = newCutProxy(t, c.storeTarget())
		// The node reaches Forge through a load balancer over the replicas, as in a hosted
		// deployment; its guild managers call Forge at the same address.
		n.httpProxy = newCutProxy(t, c.balancer(t).addr)
	}
	args := append([]string{"client",
		"--server", "http://" + n.httpProxy.addr,
		"--node-id", n.id, "--data-dir", n.dataDir,
		"--cpus", "4", "--memory", "4096", "--metrics-addr", "127.0.0.1:0",
		"--default-supervisor", "process", "--client-dependency-prewarm", "guild", "--uv-python", "3.13.13",
	}, c.storeFlags(c.proxiedStore(n.storeProxy))...)
	n.out = &bytes.Buffer{}
	var env []string
	if c.backend == "redis" {
		// The node's agents reach the store as the node does, through its network.
		host, port, _ := net.SplitHostPort(n.storeProxy.addr)
		env = []string{"REDIS_HOST=" + host, "REDIS_PORT=" + port}
	}
	n.pid, n.done = c.spawn(t, args, n.out, env...)
	c.waitNode(t, n.id)
}

func (c *authCluster) storeTarget() string {
	if c.backend == "nats" {
		u, _ := url.Parse(c.storeAddr)
		return u.Host
	}
	return c.storeAddr
}

func (c *authCluster) proxiedStore(p *cutProxy) string {
	if c.backend == "nats" {
		return "nats://" + p.addr
	}
	return p.addr
}

func (c *authCluster) spawn(t *testing.T, args []string, out *bytes.Buffer, extraEnv ...string) (int, chan error) {
	cmd := exec.Command(c.bin, args...)
	cmd.Dir = c.forgeRoot
	cmd.Env = append(c.env(), extraEnv...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGCONT)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if t.Failed() {
			t.Logf("%s %s output:\n%s", filepath.Base(c.bin), args[0], out.String())
		}
	})
	return pid, done
}

func (c *authCluster) waitReady(t *testing.T, base string) {
	require.NoError(t, waitFor(30*time.Second, 200*time.Millisecond, func() error {
		resp, err := http.Get(base + "/readyz")
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("readyz %d", resp.StatusCode)
		}
		return nil
	}), "server %s did not become ready", base)
}

func (c *authCluster) waitNode(t *testing.T, id string) {
	require.NoError(t, waitFor(30*time.Second, 250*time.Millisecond, func() error {
		resp, err := http.Get(c.base() + "/nodes")
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(body), id) {
			return fmt.Errorf("node %s not listed", id)
		}
		return nil
	}), "node %s did not register", id)
}

func (c *authCluster) base() string { return "http://" + c.servers[c.upReplica()].listen }

// upReplica is the replica the test talks to: the one chosen by c.via while it is up, as a load
// balancer would send it.
func (c *authCluster) upReplica() int {
	for k := 0; k < len(c.servers); k++ {
		i := (c.via + k) % len(c.servers)
		if c.servers[i].pid != 0 {
			return i
		}
	}
	return c.via
}

// ---------------------------------------------------------------------------------------------
// Faults
// ---------------------------------------------------------------------------------------------

// pauseAll stops every process of the deployment and its agents, as a laptop's sleep does.
func (c *authCluster) pauseAll(t *testing.T, d time.Duration) {
	groups := c.allAgentGroups(t)
	for _, s := range c.servers {
		groups = append(groups, s.pid)
	}
	for _, n := range c.nodes {
		groups = append(groups, n.pid)
	}
	signalGroups(groups, syscall.SIGSTOP)
	time.Sleep(d)
	signalGroups(groups, syscall.SIGCONT)
}

// pauseNode stops a node and its agents, as a paused VM does.
func (c *authCluster) pauseNode(t *testing.T, n *authNode, d time.Duration) {
	groups := append(c.agentGroupsOn(t, n), n.pid)
	signalGroups(groups, syscall.SIGSTOP)
	time.Sleep(d)
	signalGroups(groups, syscall.SIGCONT)
}

// crashNode kills a node and its agents, as a machine's death does, and boots it again 20 s later.
func (c *authCluster) crashNode(t *testing.T, n *authNode) {
	groups := append(c.agentGroupsOn(t, n), n.pid)
	signalGroups(groups, syscall.SIGKILL)
	if err := <-n.done; err != nil {
		t.Logf("%s exited: %v", n.id, err)
	}
	time.Sleep(20 * time.Second)
	c.startNode(t, n)
}

func (c *authCluster) cutNode(_ *testing.T, n *authNode) {
	n.storeProxy.cut()
	n.httpProxy.cut()
}

func (c *authCluster) healNode(_ *testing.T, n *authNode) {
	n.storeProxy.heal()
	n.httpProxy.heal()
}

func (c *authCluster) killServer(t *testing.T, i int) {
	s := c.servers[i]
	_ = syscall.Kill(-s.pid, syscall.SIGKILL)
	if err := <-s.done; err != nil {
		t.Logf("%s exited: %v", s.listen, err)
	}
	s.pid = 0
}

func (c *authCluster) pauseServer(_ *testing.T, i int, d time.Duration) {
	pid := c.servers[i].pid
	_ = syscall.Kill(-pid, syscall.SIGSTOP)
	time.Sleep(d)
	_ = syscall.Kill(-pid, syscall.SIGCONT)
}

// blipStore stops the store for a moment, as a failover or a network blip to it does.
func (c *authCluster) blipStore(_ *testing.T, d time.Duration) {
	_ = syscall.Kill(-c.storePID, syscall.SIGSTOP)
	time.Sleep(d)
	_ = syscall.Kill(-c.storePID, syscall.SIGCONT)
}

// leaderReplica reads the design's leader lease row: the replica whose API address it names.
func (c *authCluster) leaderReplica(t *testing.T) int {
	db, err := sql.Open("pgx", c.dbURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var addr string
	err = db.QueryRow("SELECT api_address FROM leader WHERE id = 1 AND expires_at > now()").Scan(&addr)
	require.NoError(t, err, "no live leader lease row")
	for i, s := range c.servers {
		_, port, _ := net.SplitHostPort(s.listen)
		if s.pid != 0 && strings.Contains(addr, ":"+port) {
			return i
		}
	}
	t.Fatalf("the leader lease names %s, which is no replica", addr)
	return -1
}

func signalGroups(groups []int, sig syscall.Signal) {
	for _, g := range groups {
		if g > 0 {
			_ = syscall.Kill(-g, sig)
		}
	}
}

// cutProxy forwards TCP to a target until it is cut: cutting closes every connection and refuses
// new ones until it heals.
type cutProxy struct {
	addr    string
	targets []string // tried in turn, from the one after the last used, until one answers
	next    int
	mu      sync.Mutex
	isCut   bool
	conns   map[net.Conn]struct{}
}

func newCutProxy(t *testing.T, target string) *cutProxy {
	return newBalancingProxy(t, []string{target})
}

// newBalancingProxy spreads connections over the targets in turn, skipping one that doesn't
// answer: a hosted deployment's load balancer in front of its replicas.
func newBalancingProxy(t *testing.T, targets []string) *cutProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &cutProxy{addr: ln.Addr().String(), targets: targets, conns: map[net.Conn]struct{}{}}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(in)
		}
	}()
	return p
}

func (p *cutProxy) serve(in net.Conn) {
	p.mu.Lock()
	if p.isCut {
		p.mu.Unlock()
		_ = in.Close()
		return
	}
	start := p.next
	p.next = (p.next + 1) % len(p.targets)
	p.mu.Unlock()
	var out net.Conn
	var err error
	for i := range p.targets {
		if out, err = net.DialTimeout("tcp", p.targets[(start+i)%len(p.targets)], time.Second); err == nil {
			break
		}
	}
	if err != nil {
		_ = in.Close()
		return
	}
	p.mu.Lock()
	p.conns[in], p.conns[out] = struct{}{}, struct{}{}
	p.mu.Unlock()
	go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
	_, _ = io.Copy(in, out)
	_ = in.Close()
	p.mu.Lock()
	delete(p.conns, in)
	delete(p.conns, out)
	p.mu.Unlock()
}

func (p *cutProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isCut = true
	for conn := range p.conns {
		_ = conn.Close()
	}
}

func (p *cutProxy) heal() {
	p.mu.Lock()
	p.isCut = false
	p.mu.Unlock()
}

// ---------------------------------------------------------------------------------------------
// The chat
// ---------------------------------------------------------------------------------------------

type authChat struct {
	guildID    string
	agents     []string
	userConn   *websocket.Conn
	sysConn    *websocket.Conn
	userEvents <-chan wsReadEvent
	tr         *wsTranscript
}

func (ch *authChat) manager() string { return ch.guildID + "#manager_agent" }

// launchChat launches the echo blueprint the way Studio does and waits until the chat answers.
func (c *authCluster) launchChat(t *testing.T) *authChat {
	rustic := c.base() + "/rustic"
	blueprintID := seedRusticUIEchoCatalogWith(t, c.client, rustic, nil)
	name := "Authority " + strconv.FormatInt(time.Now().UnixNano()%1e9, 10)
	guildID := launchGuildFromBlueprint(t, c.client, rustic, blueprintID, name)
	c.guildID = guildID
	createRusticUIBoards(t, c.client, rustic, guildID, name)
	c.relaunch(t, &authChat{guildID: guildID})
	waitGuildRunning(t, c.client, c.base(), guildID, authLaunchTimeout)

	ch := &authChat{guildID: guildID}
	participants := ch.connect(t, c)
	echo := requireParticipant(t, participants, "bot", "Echo Agent")
	user := requireParticipant(t, participants, "human", "")
	ch.agents = []string{ch.manager(), asString(t, echo["id"], "echo id"), asString(t, user["id"], "user id")}
	ch.say(t, "hello")
	c.requireOneCopyEach(t, ch.agents)
	return ch
}

func (ch *authChat) connect(t *testing.T, c *authCluster) []map[string]interface{} {
	wsBase := "ws://" + c.servers[c.upReplica()].listen
	wsID := getRusticUIWSID(t, c.client, c.base()+"/rustic", ch.guildID)
	ch.sysConn = openRusticUISocket(t, wsBase, wsID, "syscomms")
	sysTr := &wsTranscript{}
	sysEvents := startWSReader(ch.sysConn, sysTr)
	waitForRusticUIHealthOK(t, ch.sysConn, sysTr, sysEvents, 3*time.Minute)
	ch.userConn = openRusticUISocket(t, wsBase, wsID, "usercomms")
	ch.tr = &wsTranscript{}
	ch.userEvents = startWSReader(ch.userConn, ch.tr)
	t.Cleanup(func() { _ = ch.sysConn.Close(); _ = ch.userConn.Close() })
	return waitForRusticUIParticipants(t, sysEvents, time.Minute)
}

// reconnect opens the chat's sockets again, as Studio does after a sleep or a server restart.
func (ch *authChat) reconnect(t *testing.T, c *authCluster) {
	if ch.sysConn != nil {
		_ = ch.sysConn.Close()
		_ = ch.userConn.Close()
	}
	ch.connect(t, c)
}

// say sends a message and requires exactly one answer.
func (ch *authChat) say(t *testing.T, text string) {
	token := fmt.Sprintf("%s %d", text, time.Now().UnixNano())
	sendChatRequest(t, ch.userConn, ch.tr, token)
	waitForEchoTextFromEvents(t, ch.userEvents, token, authEchoTimeout, authDupGuard)
}

func (c *authCluster) relaunch(t *testing.T, ch *authChat) {
	_, _ = postJSON(t, c.client, fmt.Sprintf("%s/api/guilds/%s/relaunch", c.base(), url.PathEscape(ch.guildID)), map[string]interface{}{}, nil)
}

func (c *authCluster) retry(t *testing.T, ch *authChat, agent string) {
	body := map[string]interface{}{"requested_by": defaultUserID}
	if agent != "" {
		body["agent_ids"] = []string{agent}
	}
	_, _ = postJSON(t, c.client, fmt.Sprintf("%s/api/guilds/%s/retry", c.base(), url.PathEscape(ch.guildID)), body, nil)
}

func (c *authCluster) stop(t *testing.T, ch *authChat) {
	resp, status := postJSON(t, c.client, fmt.Sprintf("%s/api/guilds/%s/stop", c.base(), url.PathEscape(ch.guildID)), map[string]interface{}{"requested_by": defaultUserID}, nil)
	require.Contains(t, []int{http.StatusOK, http.StatusAccepted}, status, "stop failed: %s", string(resp))
}

// requireNoFailure checks what Studio shows: the guild isn't in error and no agent records a
// launch failure.
func (c *authCluster) requireNoFailure(t *testing.T, ch *authChat) {
	g := getJSONMap(t, c.client, fmt.Sprintf("%s/api/guilds/%s", c.base(), url.PathEscape(ch.guildID)))
	require.NotEqual(t, "error", g["status"], "the chat shows an error: %v", g["last_error"])
	require.Nil(t, g["last_error"], "the guild records a launch failure")
	if agents, ok := g["agents"].([]interface{}); ok {
		for _, a := range agents {
			if m, ok := a.(map[string]interface{}); ok {
				require.Nil(t, m["last_error"], "agent %v records a launch failure: %v", m["id"], m["last_error"])
			}
		}
	}
}

// ---------------------------------------------------------------------------------------------
// Counting copies from the operating system
// ---------------------------------------------------------------------------------------------

// agentProcess is one running copy of an agent: its process group, found by its working
// directory <data>/agents/<org>/<guild>/<agent> (supervisor/process.go resolveAgentWorkDir).
type agentProcess struct {
	agent string
	group int
	node  string
}

// groupStopped reports whether every process of the group is stopped (SIGSTOP), as a paused VM's
// are.
func groupStopped(group int) bool {
	out, err := exec.Command("ps", "-A", "-o", "pgid=,stat=").Output()
	if err != nil {
		return false
	}
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != strconv.Itoa(group) {
			continue
		}
		found = true
		if !strings.HasPrefix(f[1], "T") {
			return false
		}
	}
	return found
}

func authSanitize(v string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(v) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), strings.ContainsRune("._-#@=", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

func (c *authCluster) agentProcesses(t *testing.T, agents []string) []agentProcess {
	out, err := exec.Command("lsof", "-d", "cwd", "-F", "pn").Output()
	if err != nil && len(out) == 0 {
		t.Fatalf("lsof: %v", err)
	}
	cwd := map[int]string{}
	pid := 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n") && pid > 0:
			cwd[pid] = line[1:]
		}
	}
	seen := map[string]bool{}
	var found []agentProcess
	prefix := "/agents/" + authSanitize(defaultOrganizationID) + "/" + authSanitize(c.guildID) + "/"
	for p, dir := range cwd {
		i := strings.Index(dir, prefix)
		if c.guildID == "" || i < 0 {
			continue
		}
		name := dir[i+len(prefix):]
		if strings.Contains(name, "/") {
			continue
		}
		names := agents
		if names == nil { // every agent of the chat
			names = []string{name}
		}
		for _, a := range names {
			if authSanitize(a) != name {
				continue
			}
			g, err := syscall.Getpgid(p)
			if err != nil {
				continue
			}
			key := fmt.Sprintf("%s/%d", a, g)
			if seen[key] {
				continue
			}
			seen[key] = true
			found = append(found, agentProcess{agent: a, group: g, node: c.nodeOfDir(dir)})
		}
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].agent+strconv.Itoa(found[i].group) < found[j].agent+strconv.Itoa(found[j].group)
	})
	return found
}

func (c *authCluster) nodeOfDir(dir string) string {
	for _, n := range c.nodes {
		if strings.HasPrefix(dir, n.dataDir) {
			return n.id
		}
	}
	if c.desktop {
		return "desktop-node"
	}
	return "unknown"
}

func (c *authCluster) processGroups(t *testing.T, agents []string) map[string]int {
	groups := map[string]int{}
	for _, p := range c.agentProcesses(t, agents) {
		groups[p.agent] = p.group
	}
	return groups
}

// allAgentGroups is every process group of the chat's agents, the ones the test didn't name too.
func (c *authCluster) allAgentGroups(t *testing.T) []int {
	var groups []int
	for _, p := range c.agentProcesses(t, nil) {
		groups = append(groups, p.group)
	}
	return groups
}

func (c *authCluster) agentGroupsOn(t *testing.T, n *authNode) []int {
	var groups []int
	for _, p := range c.agentProcesses(t, nil) {
		if p.node == n.id {
			groups = append(groups, p.group)
		}
	}
	return groups
}

func (c *authCluster) oneCopyEach(t *testing.T, agents []string) error {
	count := map[string]int{}
	where := map[string][]string{}
	for _, p := range c.agentProcesses(t, agents) {
		count[p.agent]++
		where[p.agent] = append(where[p.agent], fmt.Sprintf("group %d on %s (%s)", p.group, p.node, groupCommands(p.group)))
	}
	for _, a := range agents {
		if count[a] != 1 {
			return fmt.Errorf("%s runs %d times: %s", a, count[a], strings.Join(where[a], "; "))
		}
	}
	return nil
}

// groupCommands lists a process group's processes, for failure messages.
func groupCommands(group int) string {
	out, _ := exec.Command("ps", "-o", "pid=,ppid=,command=", "-g", strconv.Itoa(group)).Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i, l := range lines {
		if len(l) > 140 {
			lines[i] = l[:140]
		}
	}
	return strings.Join(lines, " | ")
}

func (c *authCluster) requireOneCopyEach(t *testing.T, agents []string) {
	require.NoError(t, c.oneCopyEach(t, agents))
}

func (c *authCluster) noCopies(t *testing.T, agents []string) error {
	if ps := c.agentProcesses(t, agents); len(ps) > 0 {
		return fmt.Errorf("%s still runs on %s", ps[0].agent, ps[0].node)
	}
	return nil
}

func (c *authCluster) noCopiesOn(t *testing.T, n *authNode, agents []string) error {
	for _, p := range c.agentProcesses(t, agents) {
		if p.node == n.id {
			return fmt.Errorf("%s still runs on %s", p.agent, n.id)
		}
	}
	return nil
}

func (c *authCluster) nodeRunning(t *testing.T, agent string) *authNode {
	for _, p := range c.agentProcesses(t, []string{agent}) {
		for _, n := range c.nodes {
			if n.id == p.node {
				return n
			}
		}
	}
	t.Fatalf("%s runs on no node", agent)
	return nil
}

func (c *authCluster) requireSameProcesses(t *testing.T, agents []string, before map[string]int) {
	after := c.processGroups(t, agents)
	for _, a := range agents {
		require.Equal(t, before[a], after[a], "%s was restarted (process group %d, now %d)", a, before[a], after[a])
	}
}

func (c *authCluster) noneOf(_ *testing.T, groups map[string]int) error {
	for a, g := range groups {
		if syscall.Kill(-g, 0) == nil {
			return fmt.Errorf("%s of the earlier run (group %d) still runs", a, g)
		}
	}
	return nil
}

func (c *authCluster) allOf(_ *testing.T, groups map[string]int) error {
	for a, g := range groups {
		if syscall.Kill(-g, 0) != nil {
			return fmt.Errorf("%s (group %d) ended", a, g)
		}
	}
	return nil
}

func (c *authCluster) requireEventually(t *testing.T, d time.Duration, what string, check func() error) {
	require.NoError(t, waitFor(d, time.Second, check), "%s within %s", what, d)
}

// copyWatch samples the agents' processes every second and remembers the longest time any agent
// ran twice.
type copyWatch struct {
	allowed time.Duration
	mu      sync.Mutex
	since   map[string]time.Time
	worst   time.Duration
	detail  string
	stop    chan struct{}
}

func (c *authCluster) watchCopies(t *testing.T, agents []string, allowed time.Duration) *copyWatch {
	w := &copyWatch{allowed: allowed, since: map[string]time.Time{}, stop: make(chan struct{})}
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-tick.C:
			}
			count := map[string][]string{}
			for _, p := range c.agentProcesses(t, agents) {
				if groupStopped(p.group) {
					// A paused VM's agents run only once it resumes: the design bounds the
					// overlap from then (agent-state-authority.md, "The bound on two copies").
					continue
				}
				count[p.agent] = append(count[p.agent], p.node)
			}
			now := time.Now()
			w.mu.Lock()
			for _, a := range agents {
				nodes := count[a]
				if len(nodes) < 2 {
					delete(w.since, a)
					continue
				}
				if _, ok := w.since[a]; !ok {
					w.since[a] = now
				}
				if d := now.Sub(w.since[a]); d >= w.worst {
					w.worst = d + time.Second
					w.detail = fmt.Sprintf("%s ran on %s for %s", a, strings.Join(nodes, " and "), w.worst)
				}
			}
			w.mu.Unlock()
		}
	}()
	t.Cleanup(func() { close(w.stop) })
	return w
}

func (w *copyWatch) check(t *testing.T) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.detail != "" && w.worst > w.allowed {
		t.Fatalf("two copies: %s (allowed %s)", w.detail, w.allowed)
	}
}
