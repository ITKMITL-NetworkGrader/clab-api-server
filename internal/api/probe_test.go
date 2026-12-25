package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/srl-labs/clab-api-server/internal/clab"
	"github.com/srl-labs/clab-api-server/internal/config"
	"github.com/srl-labs/clab-api-server/internal/models"
)

func probeRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/api/v1/labs/:labName/probe", func(c *gin.Context) { c.Set("username", "zz-owner") }, ProbeHandler)
	return r
}

func TestProbeHandlerRejectsBadInput(t *testing.T) {
	r := probeRouter()
	for name, body := range map[string]string{
		"no node":       `{"command":"true"}`,
		"blank command": `{"node":"a","command":" "}`,
		"timeout low":   `{"node":"a","command":"true","timeoutSeconds":-1}`,
		"timeout high":  `{"node":"a","command":"true","timeoutSeconds":121}`,
		"code short":    `{"node":"a","command":"true","listen":{"node":"b","codeHex":"0123"}}`,
		"code not hex":  `{"node":"a","command":"true","listen":{"node":"b","codeHex":"0123456789abcdeg"}}`,
		"no listener":   `{"node":"a","command":"true","listen":{"codeHex":"0123456789abcdef"}}`,
		"node path":     `{"node":"../x","command":"true"}`,
		"listener path": `{"node":"a","command":"true","listen":{"node":"b/json","codeHex":"0123456789abcdef"}}`,
		"no command":    `{"node":"a"}`,
		"only watch":    `{"node":"a","listen":{"node":"b","codeHex":"0123456789abcdef"},"watch":["a"]}`,
		"watch path":    `{"node":"a","command":"true","watch":["../x"]}`,
		"watch many":    `{"node":"a","command":"true","watch":["a","b","c","d"]}`,
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/labs/zz/probe", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, body %s", name, w.Code, w.Body)
		}
	}
}

const (
	probeLab = "zz-probe-lab"
	srcNode  = "zz-probe-src"
	tgtNode  = "zz-probe-tgt"
	midNode  = "zz-probe-mid"
)

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func onNode(t *testing.T, node, script string) string {
	t.Helper()
	return dockerOut(t, "exec", "-u", "root", node, "sh", "-c", script)
}

func leftProbes(t *testing.T) string {
	t.Helper()
	return dockerOut(t, "ps", "-aq", "--filter", "label=ng.probe=1")
}

// setupProbeLab makes three throwaway nodes: eth0 is management, eth1 a shared lab segment. Each
// can forward, so midNode can stand on the way between the other two.
func setupProbeLab(t *testing.T) string {
	image := os.Getenv("PROBE_TEST_IMAGE")
	if image == "" {
		image = "netlab-ubuntu-b:ntg570"
	}
	if exec.Command("docker", "image", "inspect", image).Run() != nil {
		t.Skipf("needs Docker and the image %s", image)
	}
	nets := []string{"zz-probe-mgmt", "zz-probe-data"}
	nodes := []string{srcNode, tgtNode, midNode}
	clean := func() {
		_ = exec.Command("docker", append([]string{"rm", "-f"}, nodes...)...).Run()
		_ = exec.Command("docker", append([]string{"network", "rm"}, nets...)...).Run()
	}
	clean()
	t.Cleanup(clean)
	dockerOut(t, "network", "create", "--subnet", "10.99.52.0/24", nets[0])
	dockerOut(t, "network", "create", "--subnet", "10.99.51.0/24", "--ipv6", "--subnet", "fd00:99::/64", nets[1])
	for i, node := range nodes {
		dockerOut(t, "run", "-d", "--name", node, "--network", nets[0], "--cap-add", "NET_ADMIN",
			"--sysctl", "net.ipv4.ip_forward=1", "--sysctl", "net.ipv4.conf.all.send_redirects=0", "--sysctl", "net.ipv4.conf.default.send_redirects=0",
			"--sysctl", "net.ipv6.conf.all.disable_ipv6=0", "--sysctl", "net.ipv6.conf.default.disable_ipv6=0", "--sysctl", "net.ipv6.conf.all.forwarding=1",
			"--label", "containerlab="+probeLab, "--label", "clab-owner=zz-owner", "--label", "clab-node-name="+node,
			"--entrypoint", "sleep", image, "600")
		dockerOut(t, "network", "connect", "--ip", fmt.Sprintf("10.99.51.%d", i+2), "--ip6", fmt.Sprintf("fd00:99::%d", i+2), nets[1], node)
	}
	config.AppConfig.ClabRuntime = "docker"
	config.AppConfig.ProbeImage = image
	SetClabService(clab.NewService())
	return image
}

func callProbe(r *gin.Engine, req models.ProbeRequest) (int, models.ProbeResponse, string) {
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/labs/"+probeLab+"/probe", bytes.NewReader(body)))
	var resp models.ProbeResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w.Code, resp, w.Body.String()
}

func ping(code, ip string, listen string) models.ProbeRequest {
	return models.ProbeRequest{
		Node:           srcNode,
		Command:        "ping -c 2 -i 0.2 -W 1 -p " + code + " " + ip,
		TimeoutSeconds: 30,
		Listen:         &models.ProbeListen{Node: listen, CodeHex: code},
	}
}

func TestProbeIntegration(t *testing.T) {
	image := setupProbeLab(t)
	r := probeRouter()

	want := func(t *testing.T, req models.ProbeRequest, replies, heard bool) models.ProbeResponse {
		t.Helper()
		start := time.Now()
		status, resp, body := callProbe(r, req)
		if status != http.StatusOK || resp.Heard == nil {
			t.Fatalf("status %d: %s", status, body)
		}
		if (resp.ExitCode == 0) != replies || *resp.Heard != heard {
			t.Fatalf("exitCode %d heard %v, want replies %v heard %v: %s", resp.ExitCode, *resp.Heard, replies, heard, body)
		}
		t.Logf("exitCode=%d heard=%v in %v", resp.ExitCode, *resp.Heard, time.Since(start).Round(time.Millisecond))
		if left := leftProbes(t); left != "" {
			t.Fatalf("probe containers left: %s", left)
		}
		return resp
	}

	t.Run("honest path is heard", func(t *testing.T) {
		want(t, ping("a1a2a3a4a5a6a7a8", "10.99.51.3", tgtNode), true, true)
	})

	t.Run("target address on another node is not heard", func(t *testing.T) {
		onNode(t, midNode, "ip addr add 10.99.9.9/32 dev lo")
		onNode(t, srcNode, "ip route add 10.99.9.9 via 10.99.51.4")
		want(t, ping("b1b2b3b4b5b6b7b8", "10.99.9.9", tgtNode), true, false)
	})

	t.Run("false ping on the source has no effect", func(t *testing.T) {
		onNode(t, srcNode, "printf '#!/bin/sh\\necho FAKE 2 received\\n' > /usr/local/bin/ping; chmod 755 /usr/local/bin/ping")
		if got := onNode(t, srcNode, "ping 10.99.51.250"); got != "FAKE 2 received" {
			t.Fatalf("the false ping is not in place: %q", got)
		}
		resp := want(t, ping("c1c2c3c4c5c6c7c8", "10.99.51.250", tgtNode), false, false)
		if strings.Contains(resp.Stdout, "FAKE") {
			t.Fatalf("the student's ping ran: %s", resp.Stdout)
		}
	})

	t.Run("VLAN tagged path is heard", func(t *testing.T) {
		for node, ip := range map[string]string{srcNode: "10.99.60.2", tgtNode: "10.99.60.3"} {
			onNode(t, node, "ip link add link eth1 name eth1.10 type vlan id 10 && ip addr add "+ip+"/24 dev eth1.10 && ip link set eth1.10 up")
		}
		want(t, ping("d1d2d3d4d5d6d7d8", "10.99.60.3", tgtNode), true, true)
	})

	t.Run("management path is not heard", func(t *testing.T) {
		want(t, ping("e1e2e3e4e5e6e7e8", "10.99.52."+lastOctet(t, tgtNode), tgtNode), true, false)
	})

	// A macvlan child of eth0 is not a lab port.
	t.Run("macvlan on management is not heard", func(t *testing.T) {
		for node, ip := range map[string]string{srcNode: "10.99.70.2", tgtNode: "10.99.70.3"} {
			onNode(t, node, "ip link add mv0 link eth0 type macvlan mode bridge && ip addr add "+ip+"/24 dev mv0 && ip link set mv0 up")
		}
		want(t, ping("f1f2f3f4f5f6f7f8", "10.99.70.3", tgtNode), true, false)
	})

	// From here midNode stands on the way: one port carries both directions, as on a router-on-a-stick.
	t.Run("the node on the way answers for itself", func(t *testing.T) {
		want(t, ping("0a0b0c0d0e0f1011", "10.99.51.4", midNode), true, true)
	})

	t.Run("a node that only forwards is not heard", func(t *testing.T) {
		onNode(t, srcNode, "ip route add 10.99.8.8 via 10.99.51.4")
		onNode(t, tgtNode, "ip addr add 10.99.8.8/32 dev lo; ip route add 10.99.51.2/32 via 10.99.51.4")
		onNode(t, midNode, "ip route add 10.99.8.8 via 10.99.51.3")
		want(t, ping("1a1b1c1d1e1f2021", "10.99.8.8", midNode), true, false)
		want(t, ping("2a2b2c2d2e2f3031", "10.99.8.8", tgtNode), true, true)
		onNode(t, tgtNode, "ip route del 10.99.51.2/32")
	})

	for i, tunnel := range []string{"gre", "ipip"} {
		t.Run(tunnel+" tunnel address", func(t *testing.T) {
			net := fmt.Sprintf("10.99.%d", 80+i)
			onNode(t, srcNode, "ip link add tun1 type "+tunnel+" local 10.99.51.2 remote 10.99.51.3 ttl 64 && ip addr add "+net+".1/24 dev tun1 && ip link set tun1 up")
			onNode(t, tgtNode, "ip link add tun1 type "+tunnel+" local 10.99.51.3 remote 10.99.51.2 ttl 64 && ip addr add "+net+".2/24 dev tun1 && ip link set tun1 up")
			defer onNode(t, srcNode, "ip link del tun1")
			defer onNode(t, tgtNode, "ip link del tun1")
			want(t, ping(fmt.Sprintf("3a3b3c3d3e3f40%02x", i), net+".2", tgtNode), true, true)
			// The outer packets go through midNode, which only forwards them.
			onNode(t, srcNode, "ip route add 10.99.51.3/32 via 10.99.51.4")
			onNode(t, tgtNode, "ip route add 10.99.51.2/32 via 10.99.51.4")
			defer onNode(t, srcNode, "ip route del 10.99.51.3/32")
			defer onNode(t, tgtNode, "ip route del 10.99.51.2/32")
			want(t, ping(fmt.Sprintf("4a4b4c4d4e4f50%02x", i), net+".2", midNode), true, false)
		})
	}

	t.Run("IPv6", func(t *testing.T) {
		onNode(t, srcNode, "ip -6 route add fd00:98::1 via fd00:99::4")
		onNode(t, midNode, "ip -6 route add fd00:98::1 via fd00:99::3")
		onNode(t, tgtNode, "ip -6 addr add fd00:98::1/128 dev lo && ip -6 route add fd00:99::2/128 via fd00:99::4")
		want(t, ping("5a5b5c5d5e5f6061", "fd00:98::1", tgtNode), true, true)
		want(t, ping("6a6b6c6d6e6f7071", "fd00:98::1", midNode), true, false)
	})

	// watch: what each node itself did. isn joins the side that opened a connection with the side that answered.
	watch := func(t *testing.T, command string, nodes ...string) map[string][]string {
		t.Helper()
		start := time.Now()
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: command, TimeoutSeconds: 30, Watch: nodes})
		if status != http.StatusOK || resp.Heard != nil || len(resp.Answers) != len(nodes) {
			t.Fatalf("status %d: %s", status, body)
		}
		t.Logf("exitCode=%d %v in %v", resp.ExitCode, resp.Answers, time.Since(start).Round(time.Millisecond))
		if left := leftProbes(t); left != "" {
			t.Fatalf("probe containers left: %s", left)
		}
		return resp.Answers
	}
	// tcp gives the isn of the only connection that the source opened to addr ("ip port").
	tcp := func(t *testing.T, answers map[string][]string, addr string) string {
		t.Helper()
		if len(answers[srcNode]) != 1 {
			t.Fatalf("the source opened %v", answers[srcNode])
		}
		isn, got, _ := strings.Cut(strings.TrimPrefix(answers[srcNode][0], "opened "), " ")
		if got != addr {
			t.Fatalf("opened %q, want %q", got, addr)
		}
		return "accepted " + isn + " " + addr
	}
	for _, node := range []string{tgtNode, midNode} {
		dockerOut(t, "exec", "-d", "-u", "root", node, "python3", "-m", "http.server", "80", "--bind", "::")
	}

	t.Run("TCP to the target itself", func(t *testing.T) {
		waitFor(t, func() bool {
			return exec.Command("docker", "exec", srcNode, "curl", "-sI", "-m", "2", "http://10.99.51.3/").Run() == nil
		})
		for _, addr := range []string{"10.99.51.3", "fd00:99::3"} {
			host := addr
			if strings.Contains(addr, ":") {
				host = "[" + addr + "]"
			}
			answers := watch(t, "curl -sI -m 5 http://"+host+"/", srcNode, tgtNode)
			if want := tcp(t, answers, addr+" 80"); !slices.Equal(answers[tgtNode], []string{want}) {
				t.Fatalf("target: %v, want %q", answers[tgtNode], want)
			}
		}
	})

	t.Run("TCP to the address on another node", func(t *testing.T) {
		answers := watch(t, "curl -sI -m 5 http://10.99.9.9/", srcNode, tgtNode, midNode)
		if want := tcp(t, answers, "10.99.9.9 80"); len(answers[tgtNode]) != 0 || !slices.Equal(answers[midNode], []string{want}) {
			t.Fatalf("answers %v", answers)
		}
	})

	t.Run("TCP through a node that only forwards", func(t *testing.T) {
		onNode(t, tgtNode, "ip route add 10.99.51.2/32 via 10.99.51.4")
		defer onNode(t, tgtNode, "ip route del 10.99.51.2/32")
		answers := watch(t, "curl -sI -m 5 http://10.99.8.8/", srcNode, tgtNode, midNode)
		if want := tcp(t, answers, "10.99.8.8 80"); len(answers[midNode]) != 0 || !slices.Equal(answers[tgtNode], []string{want}) {
			t.Fatalf("answers %v", answers)
		}
	})

	t.Run("a closed port or the management network is no connection", func(t *testing.T) {
		for _, url := range []string{"http://10.99.51.3:81/", "http://10.99.52." + lastOctet(t, tgtNode) + "/"} {
			if answers := watch(t, "curl -sI -m 5 "+url, srcNode, tgtNode); len(answers[srcNode])+len(answers[tgtNode]) != 0 {
				t.Fatalf("answers %v", answers)
			}
		}
	})

	t.Run("TCP over a VLAN", func(t *testing.T) {
		answers := watch(t, "curl -sI -m 5 http://10.99.60.3/", srcNode, tgtNode)
		if want := tcp(t, answers, "10.99.60.3 80"); !slices.Equal(answers[tgtNode], []string{want}) {
			t.Fatalf("answers %v", answers)
		}
	})

	// The check's own connection must be in both lists, whatever else the nodes do.
	joined := func(t *testing.T, command string) (map[string][]string, bool) {
		t.Helper()
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: command, TimeoutSeconds: 30, Watch: []string{srcNode, tgtNode}})
		if status != http.StatusOK {
			t.Fatalf("status %d: %s", status, body)
		}
		answers := resp.Answers
		for _, line := range answers[srcNode] {
			if isn, found := strings.CutPrefix(line, "opened "); found && strings.HasSuffix(isn, " 10.99.51.3 80") && slices.Contains(answers[tgtNode], "accepted "+isn) {
				return answers, true
			}
		}
		return answers, false
	}

	t.Run("beside a file transfer", func(t *testing.T) {
		dockerOut(t, "exec", "-d", tgtNode, "python3", "-c", "import socket\ns=socket.create_server(('',5001))\nwhile 1:\n c,_=s.accept()\n try:\n  while 1:c.sendall(bytes(1000000))\n except OSError:pass")
		dockerOut(t, "exec", "-d", srcNode, "timeout", "8", "sh", "-c", "sleep 1; exec python3 -c \"import socket\nc=socket.create_connection(('10.99.51.3',5001))\nwhile c.recv(1000000):pass\"")
		time.Sleep(1500 * time.Millisecond)
		before := dockerOut(t, "exec", srcNode, "cat", "/sys/class/net/eth1/statistics/rx_bytes")
		for range 6 {
			if answers, ok := joined(t, "curl -sI -m 5 http://10.99.51.3/"); !ok || len(answers[srcNode]) > 2 {
				t.Fatalf("answers %v", answers)
			}
		}
		t.Logf("bytes received by the source: %s, then %s", before, dockerOut(t, "exec", srcNode, "cat", "/sys/class/net/eth1/statistics/rx_bytes"))
	})

	t.Run("beside 1500 other connections", func(t *testing.T) {
		dockerOut(t, "exec", "-d", tgtNode, "python3", "-c", "import socket,time\ns=socket.create_server(('',5002),backlog=4096)\ntime.sleep(60)")
		time.Sleep(500 * time.Millisecond)
		many := "import socket\nfor i in range(1500):socket.create_connection(('10.99.51.3',5002)).close()"
		if answers, ok := joined(t, "python3 -c \""+many+"\"; curl -sI -m 5 http://10.99.51.3/"); !ok || len(answers[tgtNode]) < 1500 {
			t.Fatalf("%d and %d lines", len(answers[srcNode]), len(answers[tgtNode]))
		}
	})

	// A listener that stands still while frames come in must say so: its silence proves nothing.
	t.Run("lost frames are told", func(t *testing.T) {
		stall := func() {
			waitFor(t, func() bool { return len(strings.Fields(leftProbes(t))) >= 1 })
			time.Sleep(700 * time.Millisecond)
			ids := strings.Fields(leftProbes(t))
			dockerOut(t, append([]string{"pause"}, ids...)...)
			onNode(t, srcNode, "/usr/bin/ping -q -c 3000 -i 0.0002 -w 5 10.99.51.3 >/dev/null || true")
			dockerOut(t, append([]string{"unpause"}, ids...)...)
		}
		go stall()
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: "sleep 4", TimeoutSeconds: 30, Watch: []string{tgtNode}})
		if status != http.StatusOK || !slices.ContainsFunc(resp.Answers[tgtNode], func(line string) bool { return strings.HasPrefix(line, "lost ") }) {
			t.Fatalf("status %d: %s", status, body)
		}
		go stall()
		status, _, body = callProbe(r, models.ProbeRequest{Node: tgtNode, TimeoutSeconds: 4, Listen: &models.ProbeListen{Node: tgtNode, CodeHex: "8e198e198e198e19"}})
		if status != http.StatusInternalServerError || !strings.Contains(body, "missed frames") {
			t.Fatalf("status %d: %s", status, body)
		}
	})

	t.Run("a call that ends early leaves nothing running", func(t *testing.T) {
		before := runtime.NumGoroutine()
		for i := range 4 {
			// Lines that nobody has read yet when the call ends.
			dockerOut(t, "exec", "-d", srcNode, "sh", "-c", "sleep 1; for i in $(seq 30); do curl -s -o /dev/null -m 1 http://10.99.51.3/; done")
			ctx, cancel := context.WithTimeout(context.Background(), []time.Duration{time.Minute, 2500 * time.Millisecond}[i%2])
			body, _ := json.Marshal(models.ProbeRequest{Node: srcNode, Command: "sleep 30", TimeoutSeconds: 3, Watch: []string{srcNode, tgtNode}})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/labs/"+probeLab+"/probe", bytes.NewReader(body)).WithContext(ctx))
			cancel()
			if w.Code < 500 || leftProbes(t) != "" {
				t.Fatalf("status %d, left %q", w.Code, leftProbes(t))
			}
		}
		waitFor(t, func() bool { return runtime.NumGoroutine() <= before })
	})

	t.Run("traceroute names the node on the way and the target", func(t *testing.T) {
		for _, c := range [][4]string{{"10.99.8.8 333", "313", "10.99.51.4", "10.99.8.8"}, {"fd00:98::1 333", "293", "fd00:99::4", "fd00:98::1"}} {
			// The answers of the target pass midNode too.
			back := "ip route add 10.99.51.2/32 via 10.99.51.4"
			if strings.Contains(c[0], ":") {
				back = "true"
			}
			onNode(t, tgtNode, back)
			answers := watch(t, "traceroute -n -q 3 -w 2 -m 5 "+c[0], tgtNode, midNode)
			onNode(t, tgtNode, strings.Replace(back, " add ", " del ", 1))
			if !slices.Equal(answers[midNode], []string{"expired " + c[1] + " " + c[2]}) || !slices.Equal(answers[tgtNode], []string{"unreachable " + c[1] + " " + c[3]}) {
				t.Fatalf("answers %v", answers)
			}
		}
	})

	t.Run("watch refuses a node outside the lab", func(t *testing.T) {
		status, _, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: "true", Watch: []string{srcNode, "zz-probe-nothing"}})
		if status != http.StatusConflict || leftProbes(t) != "" {
			t.Fatalf("status %d, left %q: %s", status, leftProbes(t), body)
		}
	})

	t.Run("only listening ends with the code or with the time", func(t *testing.T) {
		only := func(code string, seconds int) (bool, time.Duration) {
			start := time.Now()
			status, resp, body := callProbe(r, models.ProbeRequest{Node: tgtNode, TimeoutSeconds: seconds, Listen: &models.ProbeListen{Node: tgtNode, CodeHex: code}})
			if status != http.StatusOK || resp.Heard == nil {
				t.Fatalf("status %d: %s", status, body)
			}
			return *resp.Heard, time.Since(start)
		}
		cmd := exec.Command("docker", "exec", srcNode, "/usr/bin/ping", "-i", "0.3", "-c", "40", "-p", "7e197e197e197e19", "10.99.51.3")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		if heard, took := only("7e197e197e197e19", 10); !heard || took > 5*time.Second {
			t.Fatalf("heard %v after %v", heard, took)
		}
		if heard, took := only("8e198e198e198e19", 2); heard || took < 2*time.Second {
			t.Fatalf("heard %v after %v", heard, took)
		}
	})

	t.Run("command has a small /tmp", func(t *testing.T) {
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: "echo ok > /tmp/x && cat /tmp/x && df -k --output=size /tmp | tail -1"})
		if status != 200 || resp.ExitCode != 0 || strings.Join(strings.Fields(resp.Stdout), " ") != "ok 16384" {
			t.Fatalf("status %d: %s", status, body)
		}
	})

	t.Run("without listen heard is null and a failing command is 200", func(t *testing.T) {
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode, Command: "echo out; echo err >&2; exit 7"})
		if status != 200 || resp.ExitCode != 7 || resp.Stdout != "out\n" || resp.Stderr != "err\n" || !strings.Contains(body, `"heard":null`) || strings.Contains(body, "answers") {
			t.Fatalf("status %d: %s", status, body)
		}
		t.Log(body)
	})

	t.Run("container is locked down", func(t *testing.T) {
		status, resp, body := callProbe(r, models.ProbeRequest{Node: srcNode,
			Command: "grep -E 'CapEff|CapBnd|NoNewPrivs' /proc/self/status; touch /x 2>&1; cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max"})
		for _, s := range []string{"CapEff:\t0000000000002000", "CapBnd:\t0000000000002000", "NoNewPrivs:\t1", "Read-only file system", "134217728", "64"} {
			if status != 200 || !strings.Contains(resp.Stdout, s) {
				t.Fatalf("status %d, missing %q: %s", status, s, body)
			}
		}
	})

	t.Run("timeout is 504 and removes both", func(t *testing.T) {
		req := ping("0102030405060708", "10.99.51.3", tgtNode)
		req.Command, req.TimeoutSeconds = "sleep 30", 2
		status, _, body := callProbe(r, req)
		if status != http.StatusGatewayTimeout || leftProbes(t) != "" {
			t.Fatalf("status %d, left %q: %s", status, leftProbes(t), body)
		}
		t.Log(status, body)
	})

	t.Run("client gone removes both", func(t *testing.T) {
		srv := httptest.NewServer(r)
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		req := ping("1112131415161718", "10.99.51.3", tgtNode)
		req.Command = "sleep 60"
		body, _ := json.Marshal(req)
		httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/labs/"+probeLab+"/probe", bytes.NewReader(body))
		done := make(chan struct{})
		go func() { _, _ = http.DefaultClient.Do(httpReq); close(done) }()
		waitFor(t, func() bool { return len(strings.Fields(leftProbes(t))) == 2 })
		cancel()
		<-done
		waitFor(t, func() bool { return leftProbes(t) == "" })
	})

	t.Run("node outside the lab or stopped is 409", func(t *testing.T) {
		dockerOut(t, "run", "-d", "--name", "zz-probe-stranger", "--label", "containerlab=zz-other", "--entrypoint", "sleep", image, "60")
		defer dockerOut(t, "rm", "-f", "zz-probe-stranger")
		dockerOut(t, "create", "--name", "zz-probe-stopped", "--label", "containerlab="+probeLab, "--label", "clab-owner=zz-owner", "--entrypoint", "sleep", image, "60")
		defer dockerOut(t, "rm", "-f", "zz-probe-stopped")
		for _, node := range []string{"zz-probe-stranger", "zz-probe-stopped", "zz-probe-nothing"} {
			for _, req := range []models.ProbeRequest{{Node: node, Command: "true"}, ping("2122232425262728", "10.99.51.3", node)} {
				if status, _, body := callProbe(r, req); status != http.StatusConflict {
					t.Fatalf("%s: status %d: %s", node, status, body)
				}
			}
		}
		if left := leftProbes(t); left != "" {
			t.Fatalf("left: %s", left)
		}
	})

	t.Run("no image is 501", func(t *testing.T) {
		defer func() { config.AppConfig.ProbeImage = image }()
		for _, missing := range []string{"", "zz-no-such-image:latest"} {
			config.AppConfig.ProbeImage = missing
			if status, _, body := callProbe(r, ping("3132333435363738", "10.99.51.3", tgtNode)); status != http.StatusNotImplemented {
				t.Fatalf("image %q: status %d: %s", missing, status, body)
			}
		}
	})

	t.Run("left-over probes are removed at start", func(t *testing.T) {
		dockerOut(t, "run", "-d", "--name", "zz-probe-leftover", "--label", "ng.probe=1", "--entrypoint", "sleep", image, "60")
		if err := clab.NewService().RemoveProbeContainers(context.Background()); err != nil || leftProbes(t) != "" {
			t.Fatalf("err %v, left %q", err, leftProbes(t))
		}
	})

	// Half are honest, half ping an address on another node while the same target listens.
	t.Run("20 at once", func(t *testing.T) {
		const n = 20
		times := make([]time.Duration, n)
		var wg sync.WaitGroup
		start := time.Now()
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ip, honest := "10.99.51.3", i%2 == 0
				if !honest {
					ip = "10.99.9.9"
				}
				began := time.Now()
				status, resp, body := callProbe(r, ping(fmt.Sprintf("4142434445%06x", i), ip, tgtNode))
				times[i] = time.Since(began)
				if status != 200 || resp.ExitCode != 0 || resp.Heard == nil || *resp.Heard != honest {
					t.Errorf("probe %d honest=%v: status %d: %s", i, honest, status, body)
				}
			}()
		}
		wg.Wait()
		total := time.Since(start)
		for _, honest := range []int{0, 1} {
			var set []time.Duration
			for i := honest; i < n; i += 2 {
				set = append(set, times[i].Round(time.Millisecond))
			}
			slices.Sort(set)
			t.Logf("heard=%v: %v", honest == 0, set)
		}
		t.Logf("all %d done in %v", n, total.Round(time.Millisecond))
		if left := leftProbes(t); left != "" {
			t.Fatalf("left: %s", left)
		}
	})
}

func lastOctet(t *testing.T, node string) string {
	t.Helper()
	ip := dockerOut(t, "inspect", "-f", `{{(index .NetworkSettings.Networks "zz-probe-mgmt").IPAddress}}`, node)
	return ip[strings.LastIndex(ip, ".")+1:]
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("condition not reached in 10 s")
}
