package engine

// relay.go — Socker userspace networking relay.
//
// Rootless VPS have no iptables, no bridges, no namespaces. Containers share
// the host network stack (the only "userspace networking" available without
// root), and `socker run -p HOST:CONT` publishes ports by running this relay:
//
//	client -> host:HOST -> relay -> 127.0.0.1:TARGET (container app)
//
// Privileged container ports are handled by the bind-shim (container-side
// remap 80 -> 10080) so apps hard-coding port 80 still work.
// This relay runs as a separate daemonized process per container so it
// outlives the CLI (`socker run -d`).

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
)

type RelayConfig struct {
	Container string       `json:"container"`
	Bindings  []store_Port `json:"bindings"`
}

type store_Port struct {
	Proto      string `json:"proto"`
	HostIP     string `json:"host_ip"`
	HostPort   int    `json:"host_port"`
	TargetPort int    `json:"target_port"`
}

// RunRelay is the `socker relay --config FILE` entrypoint. Runs forever until
// the config file disappears or SIGTERM/SIGINT arrives.
func RunRelay(configPath string) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("socker relay: cannot read config: %v", err)
	}
	var rc RelayConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return fmt.Errorf("socker relay: invalid config: %v", err)
	}
	if len(rc.Bindings) == 0 {
		return fmt.Errorf("socker relay: no bindings")
	}

	var listeners []io.Closer
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()

	for _, b := range rc.Bindings {
		host := b.HostIP
		if host == "" {
			host = "0.0.0.0"
		}
		switch b.Proto {
		case "tcp", "":
			ln, err := net.Listen("tcp", net.JoinHostPort(host, fmt.Sprint(b.HostPort)))
			if err != nil {
				return fmt.Errorf("socker relay: cannot publish %s:%d (%v) — port already in use?", host, b.HostPort, err)
			}
			listeners = append(listeners, ln)
			go serveTCP(ln, b.TargetPort, rc.Container)
		case "udp":
			addr := net.JoinHostPort(host, fmt.Sprint(b.HostPort))
			pc, err := net.ListenPacket("udp", addr)
			if err != nil {
				return fmt.Errorf("socker relay: cannot publish udp %s:%d (%v)", host, b.HostPort, err)
			}
			listeners = append(listeners, pc)
			go serveUDP(pc, b.TargetPort)
		default:
			return fmt.Errorf("socker relay: unknown proto %q", b.Proto)
		}
	}

	// lifeline: exit when the container state disappears
	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-ticker.C:
			if _, err := os.Stat(configPath); err != nil {
				return nil // container removed
			}
		}
	}
}

func serveTCP(ln net.Listener, target int, cid string) {
	tgt := net.JoinHostPort("127.0.0.1", fmt.Sprint(target))
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		upstream, err := net.DialTimeout("tcp", tgt, 5*time.Second)
		if err != nil {
			conn.Close()
			continue
		}
		go func(c1, c2 net.Conn) {
			done := make(chan struct{}, 2)
			go func() { io.Copy(c2, c1); c2.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
			go func() { io.Copy(c1, c2); c1.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
			<-done
			<-done
			c1.Close()
			c2.Close()
		}(conn, upstream)
	}
}

// serveUDP implements a tiny per-client NAT: each remote addr gets its own
// upstream socket; replies are routed back.
func serveUDP(pc net.PacketConn, target int) {
	tgt := net.JoinHostPort("127.0.0.1", fmt.Sprint(target))
	type chanEntry struct {
		conn    *net.UDPConn
		lastUse time.Time
	}
	m := make(map[string]*chanEntry)
	buf := make([]byte, 65535)
	idle := 90 * time.Second

	cleanup := time.NewTicker(10 * time.Second)
	defer cleanup.Stop()

	for {
		pc.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, src, err := pc.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				select {
				case <-cleanup.C:
					for k, e := range m {
						if time.Since(e.lastUse) > idle {
							e.conn.Close()
							delete(m, k)
						}
					}
				default:
				}
				continue
			}
			return
		}
		key := src.String()
		e, ok := m[key]
		if !ok || e.conn == nil {
			up, err := net.DialTimeout("udp", tgt, 3*time.Second)
			if err != nil {
				continue
			}
			u := up.(*net.UDPConn)
			e = &chanEntry{conn: u}
			m[key] = e
			go func(src net.Addr, u *net.UDPConn) {
				rbuf := make([]byte, 65535)
				for {
					u.SetReadDeadline(time.Now().Add(idle))
					n, _, err := u.ReadFrom(rbuf)
					if err != nil {
						return
					}
					pc.WriteTo(rbuf[:n], src)
				}
			}(src, u)
		}
		e.lastUse = time.Now()
		e.conn.Write(buf[:n])
	}
}
