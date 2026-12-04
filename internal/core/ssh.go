package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/melbahja/goph"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/term"
)

const (
	defaultRemoteKillAfter = 30 * time.Second
	clientTimeoutBuffer    = 5 * time.Second
	defaultPTYWidth        = 120
	defaultPTYHeight       = 40
	defaultPTYTerm         = "xterm-256color"
	defaultKeepaliveEvery  = 30 * time.Second
	defaultKeepaliveWait   = 10 * time.Second
	defaultInputWriteWait  = 10 * time.Second
	// streamCaptureLimit bounds the output kept for the run log when the same
	// output is streamed to the console.
	streamCaptureLimit = 4 << 20
)

type TransferResult struct {
	Bytes        int64
	Files        int
	Directories  int
	Elapsed      time.Duration
	LocalSHA256  string
	RemoteSHA256 string
	SHA256OK     bool
}

type TransferOptions struct {
	SHA256        bool
	RemoveDir     bool
	StartProgress func(int64) bool
	Progress      func(int64)
}

type TransferJob struct {
	LocalPath  string
	RemotePath string
	RemoteDir  bool
}

type LoginOptions struct {
	Stdin  *os.File
	Stdout io.Writer
	Stderr io.Writer
	Term   string
}

type RemoteClient interface {
	Run(string) ([]byte, error)
	RunContext(context.Context, string) ([]byte, error)
	SendRequest(string, bool, []byte) (bool, []byte, error)
	NewSession() (*ssh.Session, error)
	NewSftp(...sftp.ClientOption) (*sftp.Client, error)
	Close() error
}

type remoteClient struct {
	*goph.Client
	closeAll func() error
	dial     func(network, addr string) (net.Conn, error)
}

func (client *remoteClient) Close() error {
	if client.closeAll != nil {
		return client.closeAll()
	}
	if client.Client == nil {
		return nil
	}
	return client.Client.Close()
}

func (client *remoteClient) Dial(network, addr string) (net.Conn, error) {
	if remoteClientDialForTest != nil {
		return remoteClientDialForTest(client, network, addr)
	}
	if client.dial != nil {
		return client.dial(network, addr)
	}
	return client.Client.Dial(network, addr)
}

var (
	newSSHClientConn        = ssh.NewClientConn
	newSSHDial              = ssh.Dial
	remoteClientDialForTest func(*remoteClient, string, string) (net.Conn, error)
	confirmUnknownHostKey   = promptConfirmUnknownHostKey
	scanSSHHostKey          = scanRemoteSSHHostKey
)

func ExecuteRemote(host Host, command string, opts RunOptions) ([]byte, error) {
	if IsCommandProxyHost(host) {
		return ExecuteCommandProxy(host, command, opts)
	}
	client, err := newSSHClient(host)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	if opts.ScriptPath != "" {
		return executeRemoteScript(client, command, opts)
	}

	remoteCommand, err := BuildRemoteRunCommand(command, opts)
	if err != nil {
		return nil, err
	}
	return runRemoteCommand(client, remoteCommand, opts)
}

// runRemoteCommand runs one prepared remote command and returns the output kept
// for the run log. With RunOptions.Stream set the output also goes to that
// writer as it arrives.
func runRemoteCommand(client RemoteClient, command string, opts RunOptions) ([]byte, error) {
	if opts.Stream != nil {
		return runRemoteStreaming(client, command, opts)
	}
	clientTimeout := remoteClientTimeout(opts)
	if clientTimeout <= 0 {
		return client.Run(command)
	}

	ctx, cancel := context.WithTimeout(context.Background(), clientTimeout)
	defer cancel()
	return client.RunContext(ctx, command)
}

// runRemoteStreaming forwards remote stdout and stderr to opts.Stream while the
// command runs, and keeps a bounded copy for the run log.
func runRemoteStreaming(client RemoteClient, command string, opts RunOptions) ([]byte, error) {
	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()

	capture := newLimitedBuffer(streamCaptureLimit)
	writers := io.MultiWriter(opts.Stream, capture)
	session.Stdout = writers
	session.Stderr = writers

	if err := session.Start(command); err != nil {
		return capture.logBytes(), err
	}

	var timedOut atomic.Bool
	if clientTimeout := remoteClientTimeout(opts); clientTimeout > 0 {
		timer := time.AfterFunc(clientTimeout, func() {
			timedOut.Store(true)
			_ = session.Close()
		})
		defer timer.Stop()
	}

	waitErr := session.Wait()
	if timedOut.Load() {
		return capture.logBytes(), fmt.Errorf("remote command timed out after %s", remoteClientTimeout(opts))
	}
	return capture.logBytes(), waitErr
}

// limitedBuffer keeps at most limit bytes and records that it dropped output.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

// Write keeps what fits and reports success: the console stream must not fail
// because the log copy hit its limit.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	room := b.limit - b.buf.Len()
	switch {
	case room <= 0:
		b.truncated = b.truncated || len(p) > 0
	case len(p) > room:
		b.buf.Write(p[:room])
		b.truncated = true
	default:
		b.buf.Write(p)
	}
	return len(p), nil
}

// logBytes returns the captured output, with a marker when output was dropped.
func (b *limitedBuffer) logBytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	data := append([]byte(nil), b.buf.Bytes()...)
	if b.truncated {
		data = append(data, fmt.Sprintf("\n[sshc: output truncated to %d MiB for the run log]\n", b.limit>>20)...)
	}
	return data
}

func LoginRemote(host Host) error {
	return LoginRemoteWithOptions(host, LoginOptions{})
}

func LoginRemoteWithOptions(host Host, opts LoginOptions) error {
	if IsCommandProxyHost(host) {
		return LoginCommandProxy(host, opts)
	}
	client, err := newSSHClient(host)
	if err != nil {
		return err
	}
	defer client.Close()
	return loginWithClient(client, "", opts)
}

func loginWithClient(client RemoteClient, command string, opts LoginOptions) error {
	opts = normalizeLoginOptions(opts)
	fd := int(opts.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return fmt.Errorf("interactive login requires terminal stdin")
	}
	width, height := loginTerminalSize(fd)

	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	if err := session.RequestPty(loginTermName(opts.Term), height, width, ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}); err != nil {
		return err
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	session.Stdout = opts.Stdout
	session.Stderr = opts.Stderr

	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer func() {
		_ = term.Restore(fd, oldState)
	}()
	stopResize := startPTYResizeLoop(fd, session)
	defer stopResize()
	stopKeepalive := startSessionKeepalive(func() error {
		return sendSSHKeepalive(client)
	}, client.Close, defaultKeepaliveEvery, defaultKeepaliveWait)
	defer stopKeepalive()

	if strings.TrimSpace(command) != "" {
		err = session.Start(command)
	} else {
		err = session.Shell()
	}
	if err != nil {
		return err
	}
	go func() {
		defer stdin.Close()
		_, copyErr := io.Copy(sessionInputWriter{
			writer:  stdin,
			timeout: defaultInputWriteWait,
			abort:   client.Close,
		}, opts.Stdin)
		if copyErr != nil {
			_ = client.Close()
		}
	}()
	return normalizeLoginWaitError(session.Wait())
}

// RemoteExitError reports the exit status of the remote shell so the CLI can end
// with that status instead of printing a failure, the way ssh does.
type RemoteExitError struct {
	Status int
}

func (e *RemoteExitError) Error() string {
	return fmt.Sprintf("remote shell exited with status %d", e.Status)
}

// normalizeLoginWaitError maps how an interactive session ended onto what ssh
// itself reports: a close without exit status stays silent, and a remote shell
// exit status is carried by RemoteExitError.
func normalizeLoginWaitError(err error) error {
	if err == nil {
		return nil
	}
	var missingExitStatus *ssh.ExitMissingError
	if errors.As(err, &missingExitStatus) {
		return nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return &RemoteExitError{Status: exitErr.ExitStatus()}
	}
	return err
}

type sessionInputWriter struct {
	writer  io.Writer
	timeout time.Duration
	abort   func() error
}

func (writer sessionInputWriter) Write(data []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	written := make(chan result, 1)
	payload := append([]byte(nil), data...)
	go func() {
		n, err := writer.writer.Write(payload)
		written <- result{n: n, err: err}
	}()
	select {
	case res := <-written:
		return res.n, res.err
	case <-time.After(writer.timeout):
		_ = writer.abort()
		return 0, fmt.Errorf("ssh session input write timed out after %s", writer.timeout)
	}
}

func sendSSHKeepalive(client interface {
	SendRequest(string, bool, []byte) (bool, []byte, error)
}) error {
	_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
	return err
}

func startSessionKeepalive(send, closeClient func() error, interval, timeout time.Duration) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				result := make(chan error, 1)
				go func() { result <- send() }()
				select {
				case err := <-result:
					if err == nil {
						continue
					}
				case <-time.After(timeout):
				case <-done:
					return
				}
				_ = closeClient()
				return
			case <-done:
				return
			}
		}
	}()
	return func() { close(done) }
}

func normalizeLoginOptions(opts LoginOptions) LoginOptions {
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	return opts
}

func loginTerminalSize(fd int) (width int, height int) {
	width, height = defaultPTYWidth, defaultPTYHeight
	if w, h, err := term.GetSize(fd); err == nil && w > 0 && h > 0 {
		width, height = w, h
	}
	return width, height
}

func loginTermName(explicit string) string {
	name := strings.TrimSpace(explicit)
	if name == "" {
		name = strings.TrimSpace(os.Getenv("TERM"))
	}
	if name == "" {
		return defaultPTYTerm
	}
	return name
}

func executeRemoteScript(client RemoteClient, command string, opts RunOptions) ([]byte, error) {
	remoteScriptPath := opts.RemoteScriptPath
	if remoteScriptPath == "" {
		remoteScriptPath = NewRemoteScriptPath(Now())
	}
	if err := uploadRemoteScript(client, opts.ScriptPath, remoteScriptPath); err != nil {
		return nil, err
	}
	if !opts.KeepRemoteScript {
		defer func() {
			_, _ = client.Run("rm -f " + shellQuote(remoteScriptPath))
		}()
	}

	if _, err := client.Run("chmod " + remoteScriptMode(opts) + " " + shellQuote(remoteScriptPath)); err != nil {
		return nil, err
	}
	runCommand, err := RenderScriptCommand(command, remoteScriptPath)
	if err != nil {
		return nil, err
	}
	remoteCommand, err := BuildRemoteCommandWithCWD(runCommand, opts.Env, opts.CWD)
	if err != nil {
		return nil, err
	}
	remoteCommand = remoteSudoCommand(remoteCommand, opts)
	remoteCommand = remoteTimeoutCommand(remoteCommand, opts)
	return runRemoteCommand(client, remoteCommand, opts)
}

func uploadRemoteScript(client RemoteClient, localPath, remotePath string) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("script path %q is a directory", localPath)
	}

	sftpClient, err := client.NewSftp()
	if err != nil {
		return err
	}
	defer sftpClient.Close()

	if err := mkdirRemoteParent(sftpClient, remotePath); err != nil {
		return err
	}
	_, err = uploadFileWithSFTP(sftpClient, localPath, remotePath, nil)
	return err
}

func NewRemoteScriptPath(value time.Time) string {
	return NewRemoteScriptPathInDir(value, "/tmp")
}

func NewRemoteScriptPathInDir(value time.Time, dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = "/tmp"
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return JoinRemotePath(dir, fmt.Sprintf("sshc-run-%d.sh", value.UnixNano()))
	}
	return JoinRemotePath(dir, fmt.Sprintf("sshc-run-%d-%x.sh", value.UnixNano(), suffix[:]))
}

func remoteScriptMode(opts RunOptions) string {
	if strings.TrimSpace(opts.SudoUser) != "" {
		return "644"
	}
	return "700"
}

func UploadRemote(host Host, localPath, remotePath string, opts TransferOptions) (result TransferResult, err error) {
	return UploadRemoteBatch(host, []TransferJob{{
		LocalPath:  localPath,
		RemotePath: remotePath,
		RemoteDir:  isLocalGlob(localPath),
	}}, opts)
}

func UploadRemoteBatch(host Host, jobs []TransferJob, opts TransferOptions) (result TransferResult, err error) {
	if err := RejectCommandProxyTransfer(host); err != nil {
		return result, err
	}
	started := time.Now()
	defer func() {
		result.Elapsed = time.Since(started)
	}()

	expandedJobs, err := expandUploadJobs(jobs, opts)
	if err != nil {
		return result, err
	}

	client, err := newSSHClient(host)
	if err != nil {
		return result, err
	}
	defer client.Close()

	sftpClient, err := client.NewSftp()
	if err != nil {
		return result, err
	}
	defer sftpClient.Close()

	if opts.RemoveDir {
		if err := validateRemoteRemoveDirPath(expandedJobs[0].RemotePath); err != nil {
			return result, err
		}
		if _, err := client.Run("rm -rf -- " + shellQuote(expandedJobs[0].RemotePath)); err != nil {
			return result, err
		}
	}

	for _, job := range expandedJobs {
		partial, err := uploadPreparedJob(client, sftpClient, job, opts)
		if err != nil {
			return result, err
		}
		result.add(partial)
	}
	if opts.SHA256 && result.Files > 0 {
		result.SHA256OK = true
	}
	return result, nil
}

func EstimateUploadBytes(jobs []TransferJob, opts TransferOptions) (int64, error) {
	expandedJobs, err := expandUploadJobs(jobs, opts)
	if err != nil {
		return 0, err
	}

	var total int64
	for _, job := range expandedJobs {
		bytes, err := localUploadBytes(job.LocalPath)
		if err != nil {
			return 0, err
		}
		total += bytes
	}
	return total, nil
}

func localUploadBytes(localPath string) (int64, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return info.Size(), nil
	}

	var total int64
	err = filepath.WalkDir(filepath.Clean(localPath), func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := os.Stat(current)
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func expandUploadJobs(jobs []TransferJob, opts TransferOptions) ([]TransferJob, error) {
	if len(jobs) == 0 {
		return nil, fmt.Errorf("upload job is required")
	}
	if opts.RemoveDir && len(jobs) != 1 {
		return nil, fmt.Errorf("--remove-dir is only supported for a single directory upload")
	}

	expanded := make([]TransferJob, 0, len(jobs))
	for _, job := range jobs {
		localPath := strings.TrimSpace(job.LocalPath)
		remotePath := strings.TrimSpace(job.RemotePath)
		if localPath == "" {
			return nil, fmt.Errorf("local path is required")
		}
		if remotePath == "" {
			return nil, fmt.Errorf("remote path is required")
		}
		if isLocalGlob(localPath) {
			if opts.RemoveDir {
				return nil, fmt.Errorf("--remove-dir is only supported for directory uploads")
			}
			matches, err := expandLocalGlob(localPath)
			if err != nil {
				return nil, err
			}
			for _, localFile := range matches {
				expanded = append(expanded, TransferJob{LocalPath: localFile, RemotePath: JoinRemotePath(remotePath, filepath.Base(localFile))})
			}
			continue
		}

		info, err := os.Stat(localPath)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() && opts.RemoveDir {
			return nil, fmt.Errorf("--remove-dir is only supported for directory uploads")
		}
		if info.IsDir() && opts.SHA256 {
			return nil, fmt.Errorf("--sha256 is only supported for file transfers")
		}
		if job.RemoteDir {
			remotePath = JoinRemotePath(remotePath, filepath.Base(localPath))
		} else if !info.IsDir() {
			remotePath = RemoteFilePath(localPath, remotePath)
		}
		expanded = append(expanded, TransferJob{LocalPath: localPath, RemotePath: remotePath})
	}
	return expanded, nil
}

func uploadPreparedJob(client RemoteClient, sftpClient *sftp.Client, job TransferJob, opts TransferOptions) (result TransferResult, err error) {
	info, err := os.Stat(job.LocalPath)
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		if err := mkdirRemoteParent(sftpClient, job.RemotePath); err != nil {
			return result, err
		}
		if opts.SHA256 {
			result.LocalSHA256, err = fileSHA256(job.LocalPath)
			if err != nil {
				return result, err
			}
		}
		bytes, err := uploadFileWithSFTP(sftpClient, job.LocalPath, job.RemotePath, opts.Progress)
		if err != nil {
			return result, err
		}
		result.Bytes += bytes
		result.Files++
		if opts.SHA256 {
			result.RemoteSHA256, err = remoteSHA256(client, job.RemotePath)
			if err != nil {
				return result, err
			}
			if err := verifySHA256(result.LocalSHA256, result.RemoteSHA256); err != nil {
				return result, err
			}
			result.SHA256OK = true
		}
		return result, nil
	}

	root := filepath.Clean(job.LocalPath)
	err = filepath.WalkDir(root, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}

		remoteCurrent := job.RemotePath
		if rel != "." {
			remoteCurrent = JoinRemotePath(job.RemotePath, filepath.ToSlash(rel))
		}
		if entry.IsDir() {
			result.Directories++
			return sftpClient.MkdirAll(remoteCurrent)
		}

		if err := mkdirRemoteParent(sftpClient, remoteCurrent); err != nil {
			return err
		}
		bytes, err := uploadFileWithSFTP(sftpClient, current, remoteCurrent, opts.Progress)
		if err != nil {
			return err
		}
		result.Bytes += bytes
		result.Files++
		return nil
	})
	return result, err
}

func (result *TransferResult) add(partial TransferResult) {
	result.Bytes += partial.Bytes
	result.Files += partial.Files
	result.Directories += partial.Directories
	if partial.LocalSHA256 != "" {
		result.LocalSHA256 = partial.LocalSHA256
	}
	if partial.RemoteSHA256 != "" {
		result.RemoteSHA256 = partial.RemoteSHA256
	}
	if partial.SHA256OK {
		result.SHA256OK = true
	}
}

func FetchRemote(host Host, remotePath, localPath string, opts TransferOptions) (result TransferResult, err error) {
	if err := RejectCommandProxyTransfer(host); err != nil {
		return result, err
	}
	started := time.Now()
	defer func() {
		result.Elapsed = time.Since(started)
	}()

	client, err := newSSHClient(host)
	if err != nil {
		return result, err
	}
	defer client.Close()

	sftpClient, err := client.NewSftp()
	if err != nil {
		return result, err
	}
	defer sftpClient.Close()

	info, err := sftpClient.Stat(remotePath)
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		if opts.StartProgress != nil && !opts.StartProgress(info.Size()) {
			opts.Progress = nil
		}
		localFile := LocalFilePath(remotePath, localPath)
		if opts.SHA256 {
			result.RemoteSHA256, err = remoteSHA256(client, remotePath)
			if err != nil {
				return result, err
			}
		}
		bytes, err := downloadFileWithSFTP(sftpClient, remotePath, localFile, opts.Progress)
		if err != nil {
			return result, err
		}
		result.Bytes += bytes
		result.Files++
		if opts.SHA256 {
			result.LocalSHA256, err = fileSHA256(localFile)
			if err != nil {
				return result, err
			}
			if err := verifySHA256(result.LocalSHA256, result.RemoteSHA256); err != nil {
				return result, err
			}
			result.SHA256OK = true
		}
		return result, nil
	}
	if opts.SHA256 {
		return result, fmt.Errorf("--sha256 is only supported for file transfers")
	}

	root := strings.TrimRight(remotePath, "/")
	if opts.StartProgress != nil {
		total, err := remoteDownloadBytes(sftpClient, root)
		if err != nil {
			return result, err
		}
		if !opts.StartProgress(total) {
			opts.Progress = nil
		}
	}
	localRoot := LocalDirPath(root, localPath)
	walker := sftpClient.Walk(root)
	for walker.Step() {
		if err := walker.Err(); err != nil {
			return result, err
		}

		remoteCurrent := walker.Path()
		localCurrent := localRoot
		if rel := RemoteRelPath(root, remoteCurrent); rel != "" {
			localCurrent = filepath.Join(localRoot, filepath.FromSlash(rel))
		}
		if walker.Stat().IsDir() {
			result.Directories++
			if err := os.MkdirAll(localCurrent, 0700); err != nil {
				return result, err
			}
			continue
		}
		bytes, err := downloadFileWithSFTP(sftpClient, remoteCurrent, localCurrent, opts.Progress)
		if err != nil {
			return result, err
		}
		result.Bytes += bytes
		result.Files++
	}
	return result, nil
}

func remoteDownloadBytes(client *sftp.Client, remotePath string) (int64, error) {
	var total int64
	walker := client.Walk(remotePath)
	for walker.Step() {
		if err := walker.Err(); err != nil {
			return 0, err
		}
		if walker.Stat().IsDir() {
			continue
		}
		total += walker.Stat().Size()
	}
	return total, nil
}

func RejectCommandProxyTransfer(host Host) error {
	if !IsCommandProxyHost(host) {
		return nil
	}
	return fmt.Errorf("host %s uses command_proxy backend; upload/download is not supported yet", HostLogName(host))
}

func newSSHClient(host Host) (RemoteClient, error) {
	return newSSHClientWithOptions(host, sshClientOptions{})
}

type sshClientOptions struct {
	DialAddress     string
	NoHostKeyPrompt bool
	TrustNewHost    bool
	// NoSecretCmd skips command-based secret sources (used by check
	// --no-secret-cmd).
	NoSecretCmd bool
}

func newSSHClientWithOptions(host Host, opts sshClientOptions) (RemoteClient, error) {
	if strings.TrimSpace(opts.DialAddress) == "" {
		opts.DialAddress = strings.TrimSpace(host.DialAddress)
	}
	if host.NoHostKeyPrompt {
		opts.NoHostKeyPrompt = true
	}
	if host.TrustNewHost {
		opts.TrustNewHost = true
	}
	if !opts.NoSecretCmd {
		resolved, err := ResolveHostSecrets(host)
		if err != nil {
			return nil, err
		}
		host = resolved
	}
	if strings.TrimSpace(host.Jump) == "" {
		return newDirectSSHClient(host, opts)
	}
	conn, err := ResolveConnectionForHost(host)
	if err != nil {
		return nil, err
	}
	return newSSHClientForConnection(conn, opts)
}

func newSSHClientForConnection(conn ResolvedConnection, opts sshClientOptions) (RemoteClient, error) {
	if conn.Jump == nil {
		return newDirectSSHClient(conn.Target, opts)
	}

	jump, err := newDirectSSHClient(*conn.Jump, opts)
	if err != nil {
		return nil, fmt.Errorf("connect jump host %s: %w", HostLogName(*conn.Jump), err)
	}

	targetAddr := net.JoinHostPort(conn.Target.IP, fmt.Sprint(conn.Target.Port))
	rawConn, err := jump.Dial("tcp", targetAddr)
	if err != nil {
		_ = jump.Close()
		return nil, fmt.Errorf("connect target host %s via jump %s: %w", HostLogName(conn.Target), HostLogName(*conn.Jump), err)
	}

	config, err := sshClientConfig(conn.Target, opts)
	if err != nil {
		_ = rawConn.Close()
		_ = jump.Close()
		return nil, err
	}
	sshConn, chans, reqs, err := newSSHClientConn(rawConn, targetAddr, config)
	if err != nil {
		_ = rawConn.Close()
		_ = jump.Close()
		return nil, fmt.Errorf("connect target host %s via jump %s: %w", HostLogName(conn.Target), HostLogName(*conn.Jump), err)
	}

	target := &goph.Client{
		Client: ssh.NewClient(sshConn, chans, reqs),
		Config: gophConfig(conn.Target, goph.Auth(config.Auth), config.Timeout, config.HostKeyCallback),
	}
	return &remoteClient{
		Client: target,
		closeAll: func() error {
			var targetErr error
			if target.Client != nil {
				targetErr = target.Close()
			}
			jumpErr := jump.Close()
			if targetErr != nil {
				return targetErr
			}
			return jumpErr
		},
		dial: target.Dial,
	}, nil
}

func newDirectSSHClient(host Host, opts sshClientOptions) (*remoteClient, error) {
	config, err := sshClientConfig(host, opts)
	if err != nil {
		return nil, err
	}
	identityAddress := knownHostAddress(host)
	dialAddress := strings.TrimSpace(opts.DialAddress)
	if dialAddress == "" {
		client, err := newSSHDial("tcp", identityAddress, config)
		if err != nil {
			return nil, err
		}
		clientConfig := gophConfig(host, goph.Auth(config.Auth), config.Timeout, config.HostKeyCallback)
		clientConfig.BannerCallback = config.BannerCallback
		return &remoteClient{
			Client: &goph.Client{Client: client, Config: clientConfig},
			closeAll: func() error {
				if client == nil || client.Conn == nil {
					return nil
				}
				return client.Close()
			},
			dial: client.Dial,
		}, nil
	}

	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	rawConn, err := net.DialTimeout("tcp", dialAddress, timeout)
	if err != nil {
		return nil, err
	}
	sshConn, chans, reqs, err := newSSHClientConn(rawConn, identityAddress, config)
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	client := ssh.NewClient(sshConn, chans, reqs)
	clientConfig := gophConfig(host, goph.Auth(config.Auth), config.Timeout, config.HostKeyCallback)
	clientConfig.BannerCallback = config.BannerCallback
	gophClient := &goph.Client{Client: client, Config: clientConfig}
	return &remoteClient{
		Client: gophClient,
		closeAll: func() error {
			return gophClient.Close()
		},
		dial: gophClient.Dial,
	}, nil
}

func gophClientConfig(host Host, opts sshClientOptions) (*goph.Config, error) {
	auth, err := hostAuth(host)
	if err != nil {
		return nil, err
	}
	timeout, err := clientConnectTimeout(host)
	if err != nil {
		return nil, err
	}
	callback, err := hostKeyCallback(host, opts)
	if err != nil {
		return nil, err
	}
	return gophConfig(host, auth, timeout, callback), nil
}

func gophConfig(host Host, auth goph.Auth, timeout time.Duration, callback ssh.HostKeyCallback) *goph.Config {
	return &goph.Config{
		User:     host.User,
		Addr:     host.IP,
		Port:     uint(host.Port),
		Auth:     auth,
		Timeout:  timeout,
		Callback: callback,
	}
}

func sshClientConfig(host Host, opts sshClientOptions) (*ssh.ClientConfig, error) {
	gophConfig, err := gophClientConfig(host, opts)
	if err != nil {
		return nil, err
	}
	config := &ssh.ClientConfig{
		User:            gophConfig.User,
		Auth:            gophConfig.Auth,
		Timeout:         gophConfig.Timeout,
		HostKeyCallback: gophConfig.Callback,
		BannerCallback:  gophConfig.BannerCallback,
	}
	algorithms, err := preferredHostKeyAlgorithms(host)
	if err != nil {
		return nil, err
	}
	if len(algorithms) > 0 {
		config.HostKeyAlgorithms = algorithms
	}
	return config, nil
}

func clientConnectTimeout(host Host) (time.Duration, error) {
	timeout, err := ParseTimeout(host.ConnectTimeout)
	if err != nil {
		return 0, err
	}
	if timeout <= 0 {
		return 20 * time.Second, nil
	}
	return timeout, nil
}

func hostKeyCallback(host Host, opts ...sshClientOptions) (ssh.HostKeyCallback, error) {
	var option sshClientOptions
	if len(opts) > 0 {
		option = opts[0]
	}
	switch strings.TrimSpace(host.HostKeyCheck) {
	case "", HostKeyCheckKnownHosts:
		path := knownHostsPath(host)
		if err := ensureKnownHostsFile(path); err != nil {
			return nil, err
		}
		callback, err := knownhosts.New(path)
		if err != nil {
			return nil, fmt.Errorf("load known_hosts %s: %w", path, err)
		}
		if option.NoHostKeyPrompt && !option.TrustNewHost {
			return callback, nil
		}
		return trustOnUnknownHostKeyCallback(path, callback), nil
	case HostKeyCheckInsecure:
		return ssh.InsecureIgnoreHostKey(), nil
	default:
		return nil, fmt.Errorf("invalid host_key_check %q, want known_hosts or insecure", host.HostKeyCheck)
	}
}

func scanRemoteSSHHostKey(host Host) (ssh.PublicKey, net.Addr, error) {
	if strings.TrimSpace(host.Jump) != "" {
		return scanRemoteSSHHostKeyViaJump(host)
	}
	address := knownHostAddress(host)
	timeout, err := clientConnectTimeout(host)
	if err != nil {
		return nil, nil, err
	}
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", address, err)
	}
	defer conn.Close()
	remote := conn.RemoteAddr()
	var key ssh.PublicKey
	config := &ssh.ClientConfig{
		User:    firstNonEmptyString(host.User, "sshc"),
		Auth:    []ssh.AuthMethod{},
		Timeout: timeout,
		HostKeyCallback: func(_ string, _ net.Addr, serverKey ssh.PublicKey) error {
			key = serverKey
			return fmt.Errorf("host key scanned")
		},
	}
	sshConn, _, _, err := newSSHClientConn(conn, address, config)
	if sshConn != nil {
		_ = sshConn.Close()
	}
	if key == nil {
		if err != nil {
			return nil, remote, fmt.Errorf("scan host key for %s: %w", address, err)
		}
		return nil, remote, fmt.Errorf("scan host key for %s: server did not provide a host key", address)
	}
	return key, remote, nil
}

func scanRemoteSSHHostKeyViaJump(host Host) (ssh.PublicKey, net.Addr, error) {
	conn, err := ResolveConnectionForHost(host)
	if err != nil {
		return nil, nil, err
	}
	if conn.Jump == nil {
		return scanRemoteSSHHostKey(clearHostJump(host))
	}

	jump, err := newDirectSSHClient(*conn.Jump, sshClientOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("connect jump host %s: %w", HostLogName(*conn.Jump), err)
	}
	defer jump.Close()

	address := knownHostAddress(conn.Target)
	rawConn, err := jump.Dial("tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect target host %s via jump %s: %w", HostLogName(conn.Target), HostLogName(*conn.Jump), err)
	}
	defer rawConn.Close()

	timeout, err := clientConnectTimeout(conn.Target)
	if err != nil {
		return nil, nil, err
	}
	var key ssh.PublicKey
	config := &ssh.ClientConfig{
		User:    firstNonEmptyString(conn.Target.User, "sshc"),
		Auth:    []ssh.AuthMethod{},
		Timeout: timeout,
		HostKeyCallback: func(_ string, _ net.Addr, serverKey ssh.PublicKey) error {
			key = serverKey
			return fmt.Errorf("host key scanned")
		},
	}
	sshConn, _, _, err := newSSHClientConn(rawConn, address, config)
	if sshConn != nil {
		_ = sshConn.Close()
	}
	if key == nil {
		if err != nil {
			return nil, rawConn.RemoteAddr(), fmt.Errorf("scan host key for %s via jump %s: %w", address, HostLogName(*conn.Jump), err)
		}
		return nil, rawConn.RemoteAddr(), fmt.Errorf("scan host key for %s via jump %s: server did not provide a host key", address, HostLogName(*conn.Jump))
	}
	return key, rawConn.RemoteAddr(), nil
}

func clearHostJump(host Host) Host {
	host.Jump = ""
	return host
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func hostAuth(host Host) (goph.Auth, error) {
	var auth goph.Auth
	passphrase := host.KeyPassphrase
	if strings.TrimSpace(host.KeyData) != "" {
		keyAuth, err := goph.RawKey(host.KeyData, passphrase)
		if err != nil {
			return nil, err
		}
		auth = append(auth, keyAuth...)
	} else if strings.TrimSpace(host.KeyPath) != "" {
		keyAuth, err := goph.Key(expandUserPath(host.KeyPath), passphrase)
		if err != nil {
			return nil, err
		}
		auth = append(auth, keyAuth...)
	}
	if host.Password != "" {
		auth = append(auth, goph.KeyboardInteractive(host.Password)...)
	}
	if len(auth) == 0 {
		return nil, fmt.Errorf("password or key_path is required")
	}
	return auth, nil
}

func mkdirRemoteParent(client *sftp.Client, remotePath string) error {
	parent := path.Dir(remotePath)
	if parent == "." || parent == "/" {
		return nil
	}
	return client.MkdirAll(parent)
}

type progressWriter struct {
	writer   io.Writer
	progress func(int64)
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if n > 0 && w.progress != nil {
		w.progress(int64(n))
	}
	return n, err
}

func uploadFileWithSFTP(client *sftp.Client, localPath, remotePath string, progress func(int64)) (int64, error) {
	localFile, err := os.Open(localPath)
	if err != nil {
		return 0, err
	}
	defer localFile.Close()

	remoteFile, err := client.Create(remotePath)
	if err != nil {
		return 0, err
	}
	defer remoteFile.Close()

	var writer io.Writer = remoteFile
	if progress != nil {
		writer = progressWriter{writer: remoteFile, progress: progress}
	}
	return io.Copy(writer, localFile)
}

func downloadFileWithSFTP(client *sftp.Client, remotePath, localPath string, progress func(int64)) (int64, error) {
	remoteFile, err := client.Open(remotePath)
	if err != nil {
		return 0, err
	}
	defer remoteFile.Close()

	if err := os.MkdirAll(filepath.Dir(localPath), 0700); err != nil {
		return 0, err
	}
	localFile, err := os.Create(localPath)
	if err != nil {
		return 0, err
	}
	defer localFile.Close()

	var writer io.Writer = localFile
	if progress != nil {
		writer = progressWriter{writer: localFile, progress: progress}
	}
	return io.Copy(writer, remoteFile)
}

func remoteSHA256(client RemoteClient, remotePath string) (string, error) {
	command := "command -v sha256sum >/dev/null 2>&1 || { echo 'sshc: remote sha256sum command not found' >&2; exit 127; }; sha256sum " + shellQuote(remotePath)
	out, err := client.Run(command)
	if err != nil {
		return "", err
	}
	return parseSHA256SumOutput(string(out))
}
