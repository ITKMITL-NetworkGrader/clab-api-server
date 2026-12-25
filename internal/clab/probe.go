package clab

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/charmbracelet/log"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/srl-labs/clab-api-server/internal/config"
)

// A probe (NetGrader NTG-792) runs a command with our own tools in the network of a lab node, so a
// program the student put on that node cannot fake the answer. It takes no lab lifecycle lock.

const (
	probeLabel        = "ng.probe"
	probeOutputLimit  = 1 << 20
	probeSetupTimeout = 30 * time.Second
	probeAfterListen  = time.Second
)

var (
	ErrProbeUnavailable = errors.New("probe is not available on this server")
	ErrProbeNode        = errors.New("node is not a running container of this lab")
	ErrProbeTimeout     = errors.New("probe command did not finish in time")
)

// The listeners read raw frames on the lab ports (eth1 and up) of a node, behind VLAN tags, GRE and
// IP-in-IP. Frames they cannot read do not count. eth0 and anything on top of it is management. A macvlan
// there is accepted: the lab host drops device-to-device traffic on the management bridge (NTG-789).
//
// Both answer the same question: did this node itself answer? An answer left a lab port and had not come
// in before with the same source address. A device that only forwards sees it come in first. A device that
// translates addresses (port forwarding) sends it from its own address, so it counts as its answer.
const probeFrames = `import re,signal,socket,sys,time
lab_port=re.compile("eth[1-9][0-9]*")

# Both unwrap down to the last IP header and give what is behind it to leaf(src,dst,proto,data).
def payload(kind,p):
    kind=int.from_bytes(kind,"big")
    if kind in (0x8100,0x88a8):
        return payload(p[2:4],p[4:])
    if kind==0x6558:
        return payload(p[12:14],p[14:])
    if kind==0x0800 and not int.from_bytes(p[6:8],"big")&0x1fff:
        return ip(p[12:16],p[16:20],p[9],p[(p[0]&15)*4:])
    if kind==0x86dd:
        src,dst,proto,p=p[8:24],p[24:40],p[6],p[40:]
        while proto in (0,43,44,60):
            if proto==44 and int.from_bytes(p[2:4],"big")>>3:
                return None
            proto,p=p[0],p[8 if proto==44 else (p[1]+1)*8:]
        return ip(src,dst,proto,p)

def ip(src,dst,proto,p):
    if proto==4:
        return payload(b"\x08\x00",p)
    if proto==41:
        return payload(b"\x86\xdd",p)
    if proto==47:
        flags=int.from_bytes(p[:2],"big")
        if not flags&0x4007:
            return payload(p[2:4],p[4+4*bin(flags&0xb000).count("1"):])
    return leaf(src,dst,proto,p)

s=socket.socket(socket.AF_PACKET,socket.SOCK_RAW,socket.htons(3))
came_in=set()
`

// probeListener waits for one echo reply that carries the code.
const probeListener = probeFrames + `code=bytes.fromhex(sys.argv[1])
def leaf(src,dst,proto,p):
    if (proto,p[0]) in ((1,0),(58,129)) and code in p[8:]:
        return src+p[4:8]

print("READY",flush=True)
while True:
    frame,addr=s.recvfrom(65535)
    if not lab_port.fullmatch(addr[0]) or code not in frame:
        continue
    try:
        reply=payload(frame[12:14],frame[14:])
    except Exception:
        continue
    if reply is None:
        continue
    if addr[2]!=socket.PACKET_OUTGOING:
        came_in.add(reply)
    elif reply not in came_in:
        break
print("HEARD",flush=True)
`

// probeWatcher lists what the node itself did until it gets SIGTERM, one line each:
//
//	opened <isn> <ip> <port>    it opened a TCP connection to ip:port, and the answer came back
//	accepted <isn> <ip> <port>  it answered a TCP connection from ip:port
//	expired <length>            it answered a UDP packet of this length with "time exceeded"
//	unreachable <length>        it answered a UDP packet of this length with "port unreachable"
//
// Address translation changes addresses and ports on the way, but neither the first sequence number of
// the side that opens a connection (isn) nor the length of a UDP packet. Those two join what two nodes saw.
// END says that every frame up to the SIGTERM was read.
const probeWatcher = probeFrames + `ICMP={(1,11,0):"expired",(1,3,3):"unreachable",(58,3,0):"expired",(58,1,4):"unreachable"}
def leaf(src,dst,proto,p):
    if proto==6 and p[13]&2:
        if p[13]&16:
            return "accepted",src,p[:2],(int.from_bytes(p[8:12],"big")-1)%2**32
        return "syn",dst,p[2:4],int.from_bytes(p[4:8],"big")
    kind=proto in (1,58) and ICMP.get((proto,p[0],p[1]))
    if kind:
        sent=p[8:]
        proto,udp=(sent[9],sent[(sent[0]&15)*4:]) if proto==1 else (sent[6],sent[40:])
        if proto==17:
            return kind,src,udp[2:4],int.from_bytes(udp[4:6],"big")

stop=0
def end(*_):
    global stop
    stop=time.monotonic()+1
signal.signal(signal.SIGTERM,end)
s.settimeout(0.1)
syns,said=set(),set()
print("READY",flush=True)
while not stop or time.monotonic()<stop:
    try:
        frame,addr=s.recvfrom(65535)
    except TimeoutError:
        if stop:
            break
        continue
    if not lab_port.fullmatch(addr[0]):
        continue
    try:
        found=payload(frame[12:14],frame[14:])
    except Exception:
        continue
    if not found:
        continue
    kind,host,port,number=found
    left=addr[2]==socket.PACKET_OUTGOING
    if not left:
        came_in.add(found)
        if kind!="accepted" or found[1:] not in syns:
            continue
        kind="opened"
    elif found in came_in:
        continue
    elif kind=="syn":
        syns.add(found[1:])
        continue
    if kind in ("opened","accepted"):
        host=socket.inet_ntop(socket.AF_INET if len(host)==4 else socket.AF_INET6,host)
        line="%s %08x %s %d"%(kind,number,host,int.from_bytes(port,"big"))
    else:
        line="%s %d"%(kind,number)
    if line not in said:
        if len(said)==1000:
            sys.exit(1)
        said.add(line)
        print(line,flush=True)
print("END",flush=True)
`

type ProbeOptions struct {
	LabName    string
	Node       string
	Command    string // empty: only listen, until the code is heard or Timeout is over
	Timeout    time.Duration
	ListenNode string // empty: no listener
	CodeHex    string
	Watch      []string // nodes whose own answers are listed
}

type ProbeResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Heard    *bool               // nil without a listener
	Answers  map[string][]string // by node, see probeWatcher; nil without Watch
}

func (s *Service) Probe(ctx context.Context, opts ProbeOptions) (*ProbeResult, error) {
	image := strings.TrimSpace(config.AppConfig.ProbeImage)
	if runtimeName := strings.TrimSpace(config.AppConfig.ClabRuntime); image == "" || (runtimeName != "" && runtimeName != "docker") {
		return nil, ErrProbeUnavailable
	}
	cli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer cli.Close()

	nodeID, err := probeNodeID(ctx, cli, opts.LabName, opts.Node)
	if err != nil {
		return nil, err
	}

	var listener *probeListenerRun
	if opts.ListenNode != "" {
		targetID, err := probeNodeID(ctx, cli, opts.LabName, opts.ListenNode)
		if err != nil {
			return nil, err
		}
		listener, err = startProbeListener(ctx, cli, image, targetID, probeListener, opts.CodeHex)
		if err != nil {
			return nil, err
		}
		defer listener.close()
	}
	if opts.Command == "" {
		heard, err := listener.heard(ctx, opts.Timeout)
		if err != nil {
			return nil, err
		}
		return &ProbeResult{Heard: &heard}, nil
	}

	watchers := make(map[string]*probeListenerRun, len(opts.Watch))
	for _, node := range opts.Watch {
		watchedID, err := probeNodeID(ctx, cli, opts.LabName, node)
		if err != nil {
			return nil, err
		}
		watcher, err := startProbeListener(ctx, cli, image, watchedID, probeWatcher)
		if err != nil {
			return nil, err
		}
		defer watcher.close()
		watchers[node] = watcher
	}

	id, remove, err := startProbeContainer(ctx, cli, image, nodeID, []string{"sh", "-c", opts.Command}, map[string]string{"/tmp": "size=16m"})
	if err != nil {
		return nil, err
	}
	defer remove()

	runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	result := &ProbeResult{}
	waitC, errC := cli.ContainerWait(runCtx, id, container.WaitConditionNotRunning)
	select {
	case status := <-waitC:
		result.ExitCode = int(status.StatusCode)
	case err := <-errC:
		if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, ErrProbeTimeout
		}
		return nil, fmt.Errorf("failed to wait for the probe: %w", err)
	}

	logs, err := cli.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return nil, fmt.Errorf("failed to read probe output: %w", err)
	}
	defer logs.Close()
	var stdout, stderr cappedBuffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, logs); err != nil {
		return nil, fmt.Errorf("failed to read probe output: %w", err)
	}
	result.Stdout, result.Stderr = stdout.String(), stderr.String()

	if listener != nil {
		heard, err := listener.heard(ctx, probeAfterListen)
		if err != nil {
			return nil, err
		}
		result.Heard = &heard
	}
	for node, watcher := range watchers {
		answers, err := watcher.answers(ctx)
		if err != nil {
			return nil, err
		}
		if result.Answers == nil {
			result.Answers = make(map[string][]string, len(watchers))
		}
		result.Answers[node] = answers
	}
	return result, nil
}

// RemoveProbeContainers removes probes left over by a server that stopped in the middle of one.
func (s *Service) RemoveProbeContainers(ctx context.Context) error {
	cli, err := dockerclient.NewClientWithOpts(dockerclient.FromEnv, dockerclient.WithAPIVersionNegotiation())
	if err != nil {
		return fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer cli.Close()

	left, err := cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", probeLabel+"=1")),
	})
	if err != nil {
		return fmt.Errorf("failed to list probe containers: %w", err)
	}
	for _, c := range left {
		removeProbeContainer(cli, c.ID)
	}
	return nil
}

func probeNodeID(ctx context.Context, cli *dockerclient.Client, labName, node string) (string, error) {
	info, err := cli.ContainerInspect(ctx, node)
	if errdefs.IsNotFound(err) {
		return "", fmt.Errorf("%w: %s", ErrProbeNode, node)
	}
	if err != nil {
		return "", fmt.Errorf("failed to inspect node %q: %w", node, err)
	}
	if info.Config == nil || info.Config.Labels["containerlab"] != labName || info.State == nil || !info.State.Running {
		return "", fmt.Errorf("%w: %s", ErrProbeNode, node)
	}
	return info.ID, nil
}

// startProbeContainer starts a locked-down container in the network of another one. The returned
// func removes it and works after the request is gone.
func startProbeContainer(ctx context.Context, cli *dockerclient.Client, image, netOf string, entrypoint []string, tmpfs map[string]string) (string, func(), error) {
	// Not cancellable: a create that is cut off can still leave a container we never learn the id of.
	setupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeSetupTimeout)
	defer cancel()

	pids := int64(64)
	created, err := cli.ContainerCreate(setupCtx,
		&container.Config{Image: image, Entrypoint: entrypoint, User: "0", Labels: map[string]string{probeLabel: "1"}},
		&container.HostConfig{
			NetworkMode:    container.NetworkMode("container:" + netOf),
			CapDrop:        []string{"ALL"},
			CapAdd:         []string{"NET_RAW"},
			ReadonlyRootfs: true,
			Tmpfs:          tmpfs,
			SecurityOpt:    []string{"no-new-privileges"},
			Resources:      container.Resources{Memory: 128 << 20, MemorySwap: 128 << 20, PidsLimit: &pids},
			LogConfig:      container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "2m", "max-file": "1"}},
		}, nil, nil, "")
	if err != nil {
		if errdefs.IsNotFound(err) && strings.Contains(err.Error(), "No such image") {
			return "", nil, fmt.Errorf("%w: image %q is missing", ErrProbeUnavailable, image)
		}
		return "", nil, fmt.Errorf("failed to create probe container: %w", err)
	}
	remove := func() { removeProbeContainer(cli, created.ID) }
	if err := cli.ContainerStart(setupCtx, created.ID, container.StartOptions{}); err != nil {
		remove()
		return "", nil, fmt.Errorf("failed to start probe container: %w", err)
	}
	return created.ID, remove, nil
}

func removeProbeContainer(cli *dockerclient.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), probeSetupTimeout)
	defer cancel()
	if err := cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !errdefs.IsNotFound(err) {
		log.Warn("Failed to remove probe container", "id", id, "error", err)
	}
}

type probeListenerRun struct {
	cli    *dockerclient.Client
	id     string
	lines  chan string // closed when the listener has exited and all its output is read
	close  func()
	remove func()
}

// startProbeListener returns once the listener has its socket open.
func startProbeListener(ctx context.Context, cli *dockerclient.Client, image, netOf, script string, args ...string) (*probeListenerRun, error) {
	id, remove, err := startProbeContainer(ctx, cli, image, netOf, append([]string{"python3", "-I", "-c", script}, args...), nil)
	if err != nil {
		return nil, err
	}
	followCtx, stopFollow := context.WithCancel(ctx)
	l := &probeListenerRun{cli: cli, id: id, lines: make(chan string, 4)}
	l.close = func() { stopFollow(); remove() }

	logs, err := cli.ContainerLogs(followCtx, id, container.LogsOptions{ShowStdout: true, Follow: true})
	if err != nil {
		l.close()
		return nil, fmt.Errorf("failed to follow the listener: %w", err)
	}
	pr, pw := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(pw, io.Discard, logs)
		_ = logs.Close()
		_ = pw.CloseWithError(err)
	}()
	go func() {
		defer close(l.lines)
		for scanner := bufio.NewScanner(pr); scanner.Scan(); {
			select {
			case l.lines <- scanner.Text():
			case <-followCtx.Done():
				return
			}
		}
	}()

	select {
	case line := <-l.lines:
		if line == "READY" {
			return l, nil
		}
		err = errors.New("listener stopped before it was ready")
	case <-time.After(probeSetupTimeout):
		err = errors.New("listener was not ready in time")
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.close()
	return nil, err
}

// answers stops a watcher and returns its lines. Like heard, it never gives a short list for a watcher that broke.
func (l *probeListenerRun) answers(ctx context.Context) ([]string, error) {
	if err := l.cli.ContainerKill(ctx, l.id, "TERM"); err != nil {
		return nil, fmt.Errorf("watcher was not running: %w", err)
	}
	lines := []string{}
	timeout := time.After(probeSetupTimeout)
	for {
		select {
		case line, open := <-l.lines:
			if !open {
				return nil, errors.New("watcher stopped before its end")
			}
			if line == "END" {
				return lines, nil
			}
			lines = append(lines, line)
		case <-timeout:
			return nil, errors.New("watcher output did not end")
		}
	}
}

// heard waits at most `wait` for the code. It never answers false for a listener that broke: false accuses the student.
func (l *probeListenerRun) heard(ctx context.Context, wait time.Duration) (bool, error) {
	select {
	case line := <-l.lines:
		if line == "HEARD" {
			return true, nil
		}
		return false, errors.New("listener stopped without an answer")
	case <-time.After(wait):
	case <-ctx.Done():
		return false, ctx.Err()
	}

	// Kill, then read the rest: a HEARD printed in the last moment is not lost.
	killErr := l.cli.ContainerKill(ctx, l.id, "KILL")
	timeout := time.After(probeSetupTimeout)
	for {
		select {
		case line, open := <-l.lines:
			if line == "HEARD" {
				return true, nil
			}
			if !open {
				if killErr != nil {
					return false, fmt.Errorf("listener was not running: %w", killErr)
				}
				return false, nil
			}
		case <-timeout:
			return false, errors.New("listener output did not end")
		}
	}
}

// cappedBuffer keeps the start of a command's output and drops the rest.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := probeOutputLimit - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
