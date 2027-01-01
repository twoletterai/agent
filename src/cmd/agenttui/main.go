// Command agenttui is a full-screen terminal client for the agent, with
// Vim keys. The agent does its work on the machine it runs on; agenttui only
// shows that work and sends messages, so it can run on another computer:
//
//	agenttui -ssh me@mac-mini
//
// That goes through SSH, because the agent listens on its own machine only
// and does not encrypt. Type :help inside for the keys.
//
//	main.go        flags and start-up
//	link.go        the connection: login, requests, reconnecting
//	ssh.go         reaching an agent through ssh
//	ui.go          the screen: panes, and what messages change
//	keys.go        what keys and : commands do
//	vim.go         Vim editing of the message being written
//	transcript.go  turning the session's events into text
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/twoletterai/agent/src/internal/paths"
)

func main() {
	addr := flag.String("addr", "ws://127.0.0.1:7700", "agent address; with -ssh, as seen from that computer")
	sshHost := flag.String("ssh", "", "connect through ssh to this host, such as me@mac-mini")
	name := flag.String("agent", envOr("AGENT_NAME", "agent"), "the agent's name, to find its token on its computer")
	tokenFile := flag.String("token-file", os.Getenv("AGENT_TOKEN_FILE"), "file holding the client token; with -ssh, on that computer (default: ~/.config/agent/tokens/NAME)")
	session := flag.String("session", "main", "session id (created if new)")
	leader := flag.String("leader", "space", "the leader key, such as space, \\ or ,")
	flag.Parse()

	if err := run(*addr, *sshHost, *name, *tokenFile, *session, *leader); err != nil {
		fmt.Fprintln(os.Stderr, "agenttui:", err)
		os.Exit(1)
	}
}

func run(addr, sshHost, name, tokenFile, session, leader string) error {
	if leader == " " {
		leader = "space"
	}
	if leader != "space" && utf8.RuneCountInString(leader) != 1 {
		return fmt.Errorf("-leader must be one character or space, not %q", leader)
	}
	target, err := url.Parse(addr)
	if err != nil || target.Host == "" || (target.Scheme != "ws" && target.Scheme != "wss") {
		return fmt.Errorf("-addr must look like ws://host:port, not %q", addr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	token, err := readToken(ctx, sshHost, name, tokenFile)
	if err != nil {
		return err
	}
	l := newLink(addr, sshHost, token, session)
	// The first connection is made before the screen is taken over, so ssh
	// can ask for a password and errors are plain to see.
	if err := l.connect(ctx, true); err != nil {
		return err
	}

	ui := newUI(ctx, l, session, leader)
	ui.exposed = sshHost == "" && target.Scheme == "ws" && !isLoopback(target.Hostname())
	program := tea.NewProgram(ui)
	go l.run(ctx, program.Send)
	_, err = program.Run()
	cancel()
	l.close()
	return err
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// readToken returns $AGENT_TOKEN, or else what the token file holds. The file
// is on the agent's computer. file "" means the one where the agent with this
// name keeps its token.
func readToken(ctx context.Context, sshHost, name, file string) (string, error) {
	if token := os.Getenv("AGENT_TOKEN"); token != "" {
		return token, nil
	}
	if sshHost != "" {
		return readTokenOverSSH(ctx, sshHost, name, file)
	}
	if file == "" {
		var err error
		if file, err = paths.TokenFile(name); err != nil {
			return "", err
		}
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("no client token: set $AGENT_TOKEN, -ssh, -agent or -token-file (%w)", err)
	}
	return strings.TrimSpace(string(data)), nil
}
