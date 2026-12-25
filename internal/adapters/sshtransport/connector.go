package sshtransport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"sshworkbench/internal/connections"
	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
	"sshworkbench/internal/terminals"
)

const (
	handshakeTimeout  = 20 * time.Second
	keepAliveInterval = 15 * time.Second
	keepAliveTimeout  = 45 * time.Second
)

type Options struct {
	// AllowAgent permits the server-side SSH agent (local mode, or remote
	// mode with an explicit owner flag).
	AllowAgent bool
	// LocalFiles permits reading private keys, ~/.ssh/known_hosts, and ProxyCommand.
	LocalFiles bool
	// StrictHostKeyConfirm forces manual confirmation on unknown host keys instead of TOFU.
	StrictHostKeyConfirm bool
}

type Connector struct {
	verifier *connections.Verifier
	options  Options
}

func New(verifier *connections.Verifier, options Options) *Connector {
	return &Connector{verifier: verifier, options: options}
}

// lease owns every client and helper connection of one authenticated
// transport, including an optional jump host. Closing it is idempotent and
// may happen concurrently with dialing (cancellation, a dying jump host), so
// resources are registered through add, which closes late arrivals at once.
type lease struct {
	mu      sync.Mutex
	client  *ssh.Client
	closers []io.Closer
	done    bool
	closed  chan struct{}
}

// add registers a resource for closing. It reports false (and closes the
// resource) when the lease is already closed.
func (transport *lease) add(closer io.Closer) bool {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	if transport.done {
		closer.Close()
		return false
	}
	transport.closers = append(transport.closers, closer)
	return true
}

func (transport *lease) current() *ssh.Client {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.client
}

func (transport *lease) Alive() bool {
	select {
	case <-transport.closed:
		return false
	default:
		return true
	}
}

func (transport *lease) Close() error {
	transport.mu.Lock()
	if transport.done {
		transport.mu.Unlock()
		return nil
	}
	transport.done = true
	closers := transport.closers
	transport.closers = nil
	close(transport.closed)
	transport.mu.Unlock()
	// Newest first: the target client before the jump client it rides on.
	for index := len(closers) - 1; index >= 0; index-- {
		closers[index].Close()
	}
	return nil
}

func (transport *lease) keepAlive(client *ssh.Client, lastRead *atomic.Int64) {
	transport.keepAliveWith(client, lastRead, keepAliveInterval, keepAliveTimeout)
}

func (transport *lease) keepAliveWith(client *ssh.Client, lastRead *atomic.Int64, interval, timeout time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-transport.closed:
				return
			case <-ticker.C:
				// Do not queue blocking keepalive probes behind active bulk transfers
				// (e.g. large port-forwarded HTTP responses or SFTP downloads).
				if time.Since(time.Unix(0, lastRead.Load())) < interval {
					continue
				}
				var done atomic.Bool
				var mu sync.Mutex
				var deadline *time.Timer
				var onTimeout func()
				onTimeout = func() {
					if done.Load() || !transport.Alive() {
						return
					}
					if time.Since(time.Unix(0, lastRead.Load())) < timeout {
						mu.Lock()
						if !done.Load() && transport.Alive() {
							deadline.Reset(interval)
						}
						mu.Unlock()
						return
					}
					transport.Close()
				}
				mu.Lock()
				deadline = time.AfterFunc(timeout, onTimeout)
				mu.Unlock()
				_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
				done.Store(true)
				mu.Lock()
				deadline.Stop()
				mu.Unlock()
				if err != nil {
					transport.Close()
					return
				}
			}
		}
	}()
	go func() {
		client.Wait()
		transport.Close()
	}()
}

// activityConn records the timestamp of the latest successful Read on the SSH
// carrier connection so keepalive probes never tear down active bulk streams.
type activityConn struct {
	net.Conn
	lastRead *atomic.Int64
}

func newActivityConn(conn net.Conn, lastRead *atomic.Int64) net.Conn {
	lastRead.Store(time.Now().UnixNano())
	return &activityConn{Conn: conn, lastRead: lastRead}
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *activityConn) CloseWrite() error {
	if hc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return nil
}

func proxyStderrFromConn(conn net.Conn) string {
	if ac, ok := conn.(*activityConn); ok {
		conn = ac.Conn
	}
	if pc, ok := conn.(*proxyConn); ok {
		return pc.stderrTail()
	}
	return ""
}

func (connector *Connector) dial(ctx context.Context, target connections.Target) (*lease, error) {
	transport := &lease{closed: make(chan struct{})}
	stop := context.AfterFunc(ctx, func() { transport.Close() })
	defer stop()
	hops := target.Hops()
	for index, hop := range hops {
		role := "target"
		if index < len(hops)-1 {
			role = "jump"
		}
		previous := transport.current()
		var connection net.Conn
		var err error
		if previous == nil {
			if hop.Host.ProxyCommand != "" {
				if !connector.options.LocalFiles {
					transport.Close()
					return nil, describe(role, fault.New(403, "proxy_command_disabled", "当前模式禁止执行 ProxyCommand。"))
				}
				connection, err = dialProxyCommand(ctx, hop.Host.ProxyCommand, hop.Host.Hostname, hop.Host.Port, hop.Host.Username)
			} else {
				connection, err = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", hop.Host.Address())
			}
		} else {
			if strings.TrimSpace(hop.Host.ProxyCommand) != "" {
				transport.Close()
				return nil, describe(role, fault.New(400, "proxy_command_unsupported_on_hop", "多跳连接中非首跳不支持本地 ProxyCommand，请移除该跳的 ProxyCommand 配置。"))
			}
			connection, err = previous.DialContext(ctx, "tcp", hop.Host.Address())
		}
		if err != nil {
			transport.Close()
			return nil, describe(role, networkError(ctx, err, previous != nil))
		}
		if pc, ok := connection.(*proxyConn); ok {
			pc.detachDialContext()
		}
		lastRead := &atomic.Int64{}
		connection = newActivityConn(connection, lastRead)
		if !transport.add(connection) {
			return nil, ctx.Err()
		}
		client, err := connector.handshake(ctx, role, connection, hop, target.Interaction)
		if err != nil {
			transport.Close()
			return nil, describe(role, err)
		}
		if !transport.add(client) {
			return nil, context.Canceled
		}
		transport.mu.Lock()
		transport.client = client
		transport.mu.Unlock()
		transport.keepAlive(client, lastRead)
	}
	if ctx.Err() != nil {
		transport.Close()
		return nil, ctx.Err()
	}
	return transport, nil
}

func describe(role string, err error) error {
	if role != "jump" {
		return err
	}
	var problem *fault.Error
	if errors.As(err, &problem) {
		copy := *problem
		copy.Message = "跳板机：" + problem.Message
		return &copy
	}
	return err
}

func (connector *Connector) handshake(ctx context.Context, role string, connection net.Conn, hop connections.Hop, interaction connections.Interaction) (*ssh.Client, error) {
	// Channels opened through a jump host do not support deadlines, so a
	// timer closes the connection instead. It pauses while a person answers.
	var timedOut atomic.Bool
	var hsCloserMu sync.Mutex
	var hsClosers []io.Closer
	var hsClosed bool
	addHandshakeCloser := func(c io.Closer) bool {
		hsCloserMu.Lock()
		defer hsCloserMu.Unlock()
		if hsClosed {
			_ = c.Close()
			return false
		}
		hsClosers = append(hsClosers, c)
		return true
	}
	closeHandshakeClosers := func() {
		hsCloserMu.Lock()
		if hsClosed {
			hsCloserMu.Unlock()
			return
		}
		hsClosed = true
		list := hsClosers
		hsClosers = nil
		hsCloserMu.Unlock()
		for _, c := range list {
			_ = c.Close()
		}
	}
	defer closeHandshakeClosers()
	stopCtxClosers := context.AfterFunc(ctx, closeHandshakeClosers)
	defer stopCtxClosers()
	timer := time.AfterFunc(handshakeTimeout, func() {
		timedOut.Store(true)
		closeHandshakeClosers()
		connection.Close()
	})
	defer timer.Stop()
	deadline := func() { timer.Reset(handshakeTimeout) }
	waitForUser := func() { timer.Stop() }
	methods, sawEncryptedKey, err := connector.authMethods(ctx, role, hop, interaction, addHandshakeCloser, waitForUser, deadline)
	if err != nil {
		return nil, err
	}
	address := hop.Host.Address()
	var verifiedMu sync.Mutex
	var verified []byte
	algorithms := ssh.SupportedAlgorithms()
	hostKeyAlgorithms := connector.preferredHostKeyAlgorithms(ctx, hop, connection.RemoteAddr(), algorithms.HostKeys)
	config := &ssh.ClientConfig{
		Config:            ssh.Config{KeyExchanges: algorithms.KeyExchanges, Ciphers: algorithms.Ciphers, MACs: algorithms.MACs},
		HostKeyAlgorithms: hostKeyAlgorithms,
		User:              hop.Host.Username,
		Auth:              methods,
		HostKeyCallback: func(_ string, remote net.Addr, publicKey ssh.PublicKey) error {
			presented := publicKey.Marshal()
			// x/crypto/ssh calls this again on every re-key, long after the
			// dial context is gone. Once verified, only the identical key is
			// accepted for the life of this connection — no lookup, no prompt.
			verifiedMu.Lock()
			pinned := verified
			verifiedMu.Unlock()
			if pinned != nil {
				if bytes.Equal(pinned, presented) {
					return nil
				}
				return fault.New(409, "host_key_changed", "服务器在会话中途更换了主机密钥，已断开连接。")
			}
			key := connections.KnownKey{Address: address, Algorithm: publicKey.Type(), Fingerprint: ssh.FingerprintSHA256(publicKey), PublicKey: presented}
			trusted, err := connector.verifier.Check(ctx, key)
			if err != nil {
				return err
			}
			if !trusted {
				knownHint := ""
				if connector.options.LocalFiles {
					knownHint = systemKnownHosts(hop.Host, remote, publicKey)
				}
				autoAccept := !connector.options.StrictHostKeyConfirm && (knownHint == "absent" || knownHint == "match") && (interaction != nil || knownHint == "match")
				if autoAccept {
					if err := connector.verifier.Accept(ctx, key); err != nil {
						return err
					}
				} else {
					if interaction == nil {
						return &fault.Error{Status: 409, Code: "host_key_unknown", Message: "此主机尚未被信任。后台操作不能接受新的主机密钥，请从连接对话框重新连接并核对指纹。", Details: map[string]string{"address": key.Address, "fingerprint": key.Fingerprint}}
					}
					prompt := connections.Prompt{Hop: role, Host: hop.Host.Label(), Address: key.Address, Algorithm: key.Algorithm, Fingerprint: key.Fingerprint, KnownHosts: knownHint}
					waitForUser()
					err = interaction.ConfirmHostKey(ctx, prompt)
					deadline()
					if err != nil {
						return err
					}
					if err := connector.verifier.Accept(ctx, key); err != nil {
						return err
					}
				}
			}
			verifiedMu.Lock()
			verified = presented
			verifiedMu.Unlock()
			return nil
		},
	}
	clientConnection, channels, requests, err := ssh.NewClientConn(connection, address, config)
	if !timer.Stop() && timedOut.Load() {
		if clientConnection != nil {
			clientConnection.Close()
		}
		return nil, fault.New(504, "ssh_handshake_timeout", "SSH 握手超时。")
	}
	if err != nil {
		if hop.Host.AuthMode == hosts.AuthAuto && strings.Contains(err.Error(), "unable to authenticate") {
			if sawEncryptedKey && hop.Credentials.Passphrase == "" {
				return nil, fault.New(400, "passphrase_required", "私钥已加密，请输入私钥口令。")
			}
			if hop.Credentials.Password == "" {
				return nil, fault.New(401, "password_required", "需要输入 SSH 密码完成登录。")
			}
		}
		mapped := handshakeError(ctx, err)
		if tail := proxyStderrFromConn(connection); tail != "" {
			var problem *fault.Error
			if errors.As(mapped, &problem) && problem.Status >= 500 {
				copyErr := *problem
				copyErr.Message = problem.Message + " ProxyCommand 输出：" + clean(tail)
				return nil, &copyErr
			}
		}
		return nil, mapped
	}
	return ssh.NewClient(clientConnection, channels, requests), nil
}

const agentQueryTimeout = 5 * time.Second

func queryAgentSigners(conn net.Conn) ([]ssh.Signer, error) {
	_ = conn.SetDeadline(time.Now().Add(agentQueryTimeout))
	signers, err := agent.NewClient(conn).Signers()
	_ = conn.SetDeadline(time.Time{})
	return signers, err
}

func (connector *Connector) authMethods(ctx context.Context, role string, hop connections.Hop, interaction connections.Interaction, addCloser func(io.Closer) bool, waitForUser, deadline func()) ([]ssh.AuthMethod, bool, error) {
	credentials := hop.Credentials
	if len(credentials.Password) > 4096 || len(credentials.Passphrase) > 4096 || len(credentials.PrivateKey) > 256*1024 {
		return nil, false, fault.New(400, "credentials_too_large", "凭据超过大小限制。")
	}
	switch hop.Host.AuthMode {
	case hosts.AuthAuto:
		var methods []ssh.AuthMethod
		sawEncryptedKey := false
		var signers []ssh.Signer
		seenKeys := map[string]bool{}
		addSigner := func(signer ssh.Signer) {
			if signer == nil {
				return
			}
			keyBytes := string(signer.PublicKey().Marshal())
			if seenKeys[keyBytes] {
				return
			}
			seenKeys[keyBytes] = true
			signers = append(signers, signer)
		}
		if len(credentials.PrivateKey) > 0 {
			signer, err := parsePrivateKey([]byte(credentials.PrivateKey), credentials.Passphrase)
			if err != nil {
				return nil, false, err
			}
			addSigner(signer)
		}
		configuredPaths := collectIdentityPaths(hop.Host)
		if connector.options.LocalFiles && len(configuredPaths) > 0 {
			for _, path := range configuredPaths {
				material, err := readIdentityFile(path)
				if err != nil {
					continue
				}
				signer, err := parsePrivateKey(material, credentials.Passphrase)
				if err != nil {
					if fault.As(err).Code == "passphrase_required" {
						sawEncryptedKey = true
					}
					continue
				}
				addSigner(signer)
			}
		}
		if connector.options.LocalFiles && len(configuredPaths) == 0 && len(credentials.PrivateKey) == 0 {
			if home, err := os.UserHomeDir(); err == nil {
				for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
					candidate := filepath.Join(home, ".ssh", name)
					material, err := readIdentityFile(candidate)
					if err != nil {
						continue
					}
					signer, err := parsePrivateKey(material, credentials.Passphrase)
					if err != nil {
						if fault.As(err).Code == "passphrase_required" {
							sawEncryptedKey = true
						}
						continue
					}
					addSigner(signer)
				}
			}
		}
		if !hop.Host.IdentitiesOnly && connector.options.AllowAgent {
			if connection, err := dialAgent(ctx); err == nil {
				if addCloser(connection) {
					if agentSigners, err := queryAgentSigners(connection); err == nil {
						for _, signer := range agentSigners {
							addSigner(signer)
						}
					}
				}
			}
		}
		if len(signers) > 0 {
			methods = append(methods, ssh.PublicKeys(signers...))
		}
		if credentials.Password != "" {
			password := credentials.Password
			var answered atomic.Bool
			answerPasswordPrompt := func(_, _ string, questions []string, echoes []bool) ([]string, error) {
				if len(questions) == 0 {
					return nil, nil
				}
				if len(questions) != 1 || echoes[0] || !plainPasswordPrompt(questions[0]) || !answered.CompareAndSwap(false, true) {
					return nil, errors.New("server asked more than a password")
				}
				return []string{password}, nil
			}
			methods = append(methods, ssh.Password(password), ssh.KeyboardInteractive(answerPasswordPrompt))
		} else if interaction != nil {
			challenge := func(name, instruction string, questions []string, echoes []bool) ([]string, error) {
				if len(questions) == 0 {
					return nil, nil
				}
				prompt := connections.Prompt{Hop: role, Host: hop.Host.Label(), Name: clean(name), Instruction: clean(instruction)}
				for index, question := range questions {
					prompt.Questions = append(prompt.Questions, connections.Question{Text: clean(question), Echo: index < len(echoes) && echoes[index]})
				}
				waitForUser()
				defer deadline()
				return interaction.Respond(ctx, prompt)
			}
			methods = append(methods, ssh.RetryableAuthMethod(ssh.KeyboardInteractive(challenge), 2))
		}
		return methods, sawEncryptedKey, nil
	case hosts.AuthPassword:
		password := credentials.Password
		var answered atomic.Bool
		// Many servers route passwords through PAM keyboard-interactive.
		// Answer only a plain password prompt, once per connection, so a
		// one-time-code question is never fed the account password.
		answerPasswordPrompt := func(_, _ string, questions []string, echoes []bool) ([]string, error) {
			if len(questions) == 0 {
				return nil, nil
			}
			if len(questions) != 1 || echoes[0] || !plainPasswordPrompt(questions[0]) || !answered.CompareAndSwap(false, true) {
				return nil, errors.New("server asked more than a password")
			}
			return []string{password}, nil
		}
		return []ssh.AuthMethod{ssh.Password(password), ssh.KeyboardInteractive(answerPasswordPrompt)}, false, nil
	case hosts.AuthKey:
		signers, err := connector.signers(hop)
		if err != nil {
			return nil, false, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, false, nil
	case hosts.AuthAgent:
		if !connector.options.AllowAgent {
			return nil, false, fault.New(403, "agent_disabled", "远程模式下默认禁止使用服务端 SSH agent。")
		}
		connection, err := dialAgent(ctx)
		if err != nil {
			return nil, false, fault.New(400, "agent_unavailable", "无法连接本机 SSH agent，请确认 agent 已启动并加载密钥。")
		}
		if !addCloser(connection) {
			return nil, false, context.Canceled
		}
		return []ssh.AuthMethod{ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
			return queryAgentSigners(connection)
		})}, false, nil
	case hosts.AuthKeyboardInteractive:
		if interaction == nil {
			return nil, false, fault.New(401, "interaction_required", "此主机需要交互式认证，后台操作不能代替你回答，请重新连接。")
		}
		challenge := func(name, instruction string, questions []string, echoes []bool) ([]string, error) {
			if len(questions) == 0 {
				return nil, nil
			}
			prompt := connections.Prompt{Hop: role, Host: hop.Host.Label(), Name: clean(name), Instruction: clean(instruction)}
			for index, question := range questions {
				prompt.Questions = append(prompt.Questions, connections.Question{Text: clean(question), Echo: index < len(echoes) && echoes[index]})
			}
			waitForUser()
			defer deadline()
			return interaction.Respond(ctx, prompt)
		}
		return []ssh.AuthMethod{ssh.RetryableAuthMethod(ssh.KeyboardInteractive(challenge), 3)}, false, nil
	default:
		return nil, false, fault.New(400, "unsupported_auth", "不支持此认证方式。")
	}
}

func (connector *Connector) preferredHostKeyAlgorithms(ctx context.Context, hop connections.Hop, remote net.Addr, supported []string) []string {
	var preferredFormats []string
	if known, err := connector.verifier.Lookup(ctx, hop.Host.Address()); err == nil && known != nil && known.Algorithm != "" {
		preferredFormats = []string{known.Algorithm}
	} else if connector.options.LocalFiles {
		preferredFormats = systemKnownHostKeyFormats(hop.Host, remote)
	}
	return orderHostKeyAlgorithms(supported, preferredFormats)
}

// defaultHostKeyPreference aligns negotiation order with OpenSSH (ed25519
// ahead of ecdsa and rsa-sha2), instead of x/crypto's RSA-first slice.
var defaultHostKeyPreference = []string{
	ssh.CertAlgoED25519v01,
	ssh.CertAlgoECDSA256v01,
	ssh.CertAlgoECDSA384v01,
	ssh.CertAlgoECDSA521v01,
	ssh.CertAlgoRSASHA256v01,
	ssh.CertAlgoRSASHA512v01,
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSASHA512,
}

func hostKeyAlgorithmsForFormat(format string) []string {
	switch format {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	case ssh.CertAlgoRSAv01:
		return []string{ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01}
	default:
		return []string{format}
	}
}

func orderHostKeyAlgorithms(supported []string, preferredFormats []string) []string {
	allowed := make(map[string]bool, len(supported))
	for _, alg := range supported {
		allowed[alg] = true
	}
	baseline := make([]string, 0, len(supported))
	seenBaseline := make(map[string]bool, len(supported))
	for _, alg := range defaultHostKeyPreference {
		if allowed[alg] && !seenBaseline[alg] {
			seenBaseline[alg] = true
			baseline = append(baseline, alg)
		}
	}
	for _, alg := range supported {
		if !seenBaseline[alg] {
			seenBaseline[alg] = true
			baseline = append(baseline, alg)
		}
	}
	if len(preferredFormats) == 0 {
		return baseline
	}
	wanted := make(map[string]bool, len(preferredFormats))
	for _, format := range preferredFormats {
		for _, alg := range hostKeyAlgorithmsForFormat(format) {
			if allowed[alg] {
				wanted[alg] = true
			}
		}
	}
	if len(wanted) == 0 {
		return baseline
	}
	ordered := make([]string, 0, len(baseline))
	for _, alg := range baseline {
		if wanted[alg] {
			ordered = append(ordered, alg)
		}
	}
	for _, alg := range baseline {
		if !wanted[alg] {
			ordered = append(ordered, alg)
		}
	}
	return ordered
}

func collectIdentityPaths(profile hosts.Profile) []string {
	var paths []string
	seen := map[string]bool{}
	if profile.IdentityFile != "" {
		seen[profile.IdentityFile] = true
		paths = append(paths, profile.IdentityFile)
	}
	for _, item := range profile.IdentityFiles {
		if item != "" && !seen[item] {
			seen[item] = true
			paths = append(paths, item)
		}
	}
	return paths
}

func parsePrivateKey(material []byte, passphrase string) (ssh.Signer, error) {
	var signer ssh.Signer
	var err error
	if passphrase == "" {
		signer, err = ssh.ParsePrivateKey(material)
	} else {
		signer, err = ssh.ParsePrivateKeyWithPassphrase(material, []byte(passphrase))
	}
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		return nil, fault.New(400, "passphrase_required", "私钥已加密，请输入私钥口令。")
	}
	if err != nil {
		return nil, fault.New(400, "invalid_private_key", "无法读取私钥，请检查格式与私钥口令。")
	}
	return signer, nil
}

func (connector *Connector) signers(hop connections.Hop) ([]ssh.Signer, error) {
	var signers []ssh.Signer
	seenKeys := map[string]bool{}
	addSigner := func(signer ssh.Signer) {
		if signer == nil {
			return
		}
		keyBytes := string(signer.PublicKey().Marshal())
		if seenKeys[keyBytes] {
			return
		}
		seenKeys[keyBytes] = true
		signers = append(signers, signer)
	}
	hasInline := len(hop.Credentials.PrivateKey) > 0
	if hasInline {
		signer, err := parsePrivateKey([]byte(hop.Credentials.PrivateKey), hop.Credentials.Passphrase)
		if err != nil {
			return nil, err
		}
		addSigner(signer)
	}
	configuredPaths := collectIdentityPaths(hop.Host)
	if !hasInline && len(configuredPaths) == 0 {
		return nil, fault.New(400, "private_key_required", "请选择私钥文件。")
	}
	if len(configuredPaths) > 0 && !connector.options.LocalFiles {
		if hasInline {
			return signers, nil
		}
		return nil, fault.New(403, "identity_file_disabled", "远程模式不读取服务端本机私钥文件，请在连接时选择私钥。")
	}
	var firstErr error
	var passphraseErr error
	for _, path := range configuredPaths {
		material, err := readIdentityFile(path)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		signer, err := parsePrivateKey(material, hop.Credentials.Passphrase)
		if err != nil {
			if fault.As(err).Code == "passphrase_required" && passphraseErr == nil {
				passphraseErr = err
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		addSigner(signer)
	}
	if len(signers) > 0 {
		return signers, nil
	}
	if passphraseErr != nil {
		return nil, passphraseErr
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, fault.New(400, "private_key_required", "请选择私钥文件。")
}

// plainPasswordPrompt accepts "Password:" and "user@host's password:" but not
// prompts for one-time, verification or token codes.
func plainPasswordPrompt(question string) bool {
	lower := strings.ToLower(strings.TrimSpace(question))
	if !strings.HasSuffix(lower, "password:") && lower != "password" {
		return false
	}
	for _, word := range []string{"one-time", "one time", "otp", "oath", "token", "code", "verification", "new password", "pin"} {
		if strings.Contains(lower, word) {
			return false
		}
	}
	return true
}

// clean keeps server-provided prompt text printable and bounded; it is shown
// to the user as plain text, never as HTML.
func clean(value string) string {
	value = strings.Map(func(character rune) rune {
		if character == '\n' || character == '\t' {
			return character
		}
		if character < 32 || character == 127 {
			return -1
		}
		return character
	}, strings.ToValidUTF8(value, "�"))
	if len(value) > 512 {
		value = value[:512]
	}
	return strings.TrimSpace(value)
}

func networkError(ctx context.Context, err error, throughJump bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if throughJump {
		return fault.New(502, "jump_forward_failed", "跳板机无法连接目标主机，请检查目标地址或跳板机的转发权限。")
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return fault.New(502, "dns_failed", "无法解析主机名，请检查地址或 DNS。")
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return fault.New(502, "connection_refused", "主机拒绝连接，请检查 SSH 端口和服务是否运行。")
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return fault.New(504, "connection_timeout", "连接主机超时，请检查网络与防火墙。")
	}
	return fault.New(502, "ssh_unreachable", "无法连接 SSH 主机，请检查地址、端口和网络。")
}

func handshakeError(ctx context.Context, err error) error {
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	message := err.Error()
	switch {
	case strings.Contains(message, "unable to authenticate"):
		return fault.New(401, "ssh_auth_failed", "SSH 认证失败，请检查用户名、凭据与服务器允许的认证方式。")
	case strings.Contains(message, "no common algorithm"):
		return fault.New(502, "ssh_algorithm_mismatch", "服务器只提供不受支持的加密算法，未降低安全要求。")
	case errors.Is(err, io.EOF) || strings.Contains(message, "connection reset"):
		return fault.New(502, "ssh_closed", "服务器在握手期间关闭了连接，可能不是 SSH 服务或拒绝了此客户端。")
	}
	return fault.New(502, "ssh_handshake_failed", "SSH 握手失败，未降低主机验证和加密要求。")
}

func (connector *Connector) OpenTerminal(ctx context.Context, target connections.Target, rows, cols int) (terminals.Shell, error) {
	transport, err := connector.dial(ctx, target)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { transport.Close() })
	defer stop()
	session, err := transport.client.NewSession()
	if err != nil {
		transport.Close()
		return nil, fault.New(502, "ssh_channel_failed", "服务器拒绝建立终端通道。")
	}
	stdout, stdoutError := session.StdoutPipe()
	stderr, stderrError := session.StderrPipe()
	stdin, stdinError := session.StdinPipe()
	if stdoutError != nil || stderrError != nil || stdinError != nil {
		transport.Close()
		return nil, fault.New(502, "ssh_pipes_failed", "无法创建终端输入输出通道。")
	}
	if err := session.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		transport.Close()
		return nil, fault.New(502, "pty_unavailable", "服务器不支持或拒绝分配 PTY。")
	}
	// Best effort: many sshd configs ignore AcceptEnv COLORTERM.
	_ = session.Setenv("COLORTERM", "truecolor")
	if err := session.Shell(); err != nil {
		transport.Close()
		return nil, fault.New(502, "shell_unavailable", "服务器无法启动交互式 shell。")
	}
	if ctx.Err() != nil {
		transport.Close()
		return nil, ctx.Err()
	}
	return &shell{session: session, stdout: stdout, stderr: stderr, stdin: stdin, transport: transport}, nil
}

type shell struct {
	session   *ssh.Session
	stdout    io.Reader
	stderr    io.Reader
	stdin     io.Writer
	transport *lease
}

func (terminal *shell) Stdout() io.Reader                { return terminal.stdout }
func (terminal *shell) Stderr() io.Reader                { return terminal.stderr }
func (terminal *shell) Input() io.Writer                 { return terminal.stdin }
func (terminal *shell) Transport() connections.Transport { return terminal.transport }
func (terminal *shell) Resize(rows, cols int) error      { return terminal.session.WindowChange(rows, cols) }
func (terminal *shell) Close() error                     { terminal.transport.Close(); return terminal.session.Close() }
func (terminal *shell) Wait() terminals.Exit             { return exitOf(terminal.session.Wait()) }

func exitOf(err error) terminals.Exit {
	if err == nil {
		code := 0
		return terminals.Exit{Code: &code}
	}
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		code := exit.ExitStatus()
		result := terminals.Exit{Code: &code, Signal: clean(exit.Signal())}
		if exit.Signal() != "" {
			result.Code = nil
		}
		return result
	}
	return terminals.Exit{Disconnected: true}
}
