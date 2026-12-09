package docker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/pkg/errors"
	"github.com/wodby/wodby-cli/pkg/exec"
)

// Client is docker client representation. Command output goes to the client's
// writers, so callers running several docker commands at once can keep each
// command's output apart; a nil writer means the process's own stream.
type Client struct {
	stdout io.Writer
	stderr io.Writer
}

type RunConfig struct {
	Image           string
	Volumes         []string
	VolumesFrom     []string
	Env             []string
	EnvFile         string
	User            string
	WorkDir         string
	Entrypoint      string
	ClearEntrypoint bool
}

type ImageConfig struct {
	User       string            `json:"User"`
	WorkingDir string            `json:"WorkingDir"`
	Labels     map[string]string `json:"Labels"`
}

type BuildConfig struct {
	Dockerfile   string
	Tags         []string
	Context      string
	BuildArgs    map[string]string
	CacheFrom    []string
	CacheTo      []string
	Load         bool
	RedactValues []string
}

// Login authorizes in the registry.
func (c *Client) Login(host string, username string, password string) error {
	return c.start(loginCommand(host, username, password), nil)
}

func loginCommand(host string, username string, password string) *exec.Cmd {
	cmd := exec.Command("docker", "login", "-u", username, "--password-stdin", host)
	cmd.Stdin = strings.NewReader(password)

	return cmd
}

// Build builds docker image.
func (c *Client) Build(config BuildConfig) error {
	args := []string{"buildx", "build"}

	if config.Load {
		args = append(args, "--load")
	}

	for _, tag := range config.Tags {
		args = append(args, "-t", tag)
	}

	for _, cacheFrom := range config.CacheFrom {
		args = append(args, "--cache-from", cacheFrom)
	}

	for _, cacheTo := range config.CacheTo {
		args = append(args, "--cache-to", cacheTo)
	}

	if len(config.BuildArgs) != 0 {
		for name, value := range config.BuildArgs {
			if value == "" {
				args = append(args, "--build-arg", name)
			} else {
				args = append(args, "--build-arg", fmt.Sprintf("%s=%s", name, value))
			}
		}
	}

	args = append(args, "-f", config.Dockerfile, config.Context)

	fmt.Fprintf(c.out(), "Building:\n docker %s\n", strings.Join(args, " "))
	cmd := exec.Command("docker", args...)

	return c.start(cmd, config.RedactValues)
}

func (c *Client) Push(image string) error {
	fmt.Fprintf(c.out(), "Pushing:\n docker push %s\n", image)
	cmd := exec.Command("docker", "push", image)

	return c.start(cmd, nil)
}

func (c *Client) Pull(image string) error {
	fmt.Fprintf(c.out(), "Pulling:\n docker pull %s\n", image)
	cmd := exec.Command("docker", "pull", "-q", image)

	return c.start(cmd, nil)
}

func (c *Client) Tag(image string, tag string) error {
	fmt.Fprintf(c.out(), "Tagging:\n docker tag %s %s\n", image, tag)
	cmd := exec.Command("docker", "tag", image, tag)

	return c.start(cmd, nil)
}

func (c *Client) GetImageDefaultUser(image string) (string, error) {
	config, err := c.GetImageConfig(image)
	if err != nil {
		return "", err
	}

	return config.User, nil
}

func (c *Client) GetImageWorkingDir(image string) (string, error) {
	config, err := c.GetImageConfig(image)
	if err != nil {
		return "", err
	}

	return config.WorkingDir, nil
}

// GetImageLayers returns the image's rootfs layer diff IDs, ordered base first.
// An image built FROM another repeats the parent's layers as a prefix of its
// own, which is what makes base image lineage checkable. The image must already
// be present locally; unlike GetImageConfig this never pulls, because it is
// also used on locally built tags that do not exist in any registry.
func (c *Client) GetImageLayers(image string) ([]string, error) {
	out, err := exec.Command("docker", "image", "inspect", image, "-f", "{{json .RootFS.Layers}}").CombinedOutput()
	if err != nil {
		return nil, errors.Wrap(err, string(out))
	}

	var layers []string
	if err := json.Unmarshal(bytes.TrimSpace(out), &layers); err != nil {
		return nil, errors.Wrap(err, "failed to decode image layers")
	}

	return layers, nil
}

func (c *Client) GetImageConfig(image string) (ImageConfig, error) {
	config := ImageConfig{}

	if err := c.Pull(image); err != nil {
		return config, err
	}

	out, err := exec.Command("docker", "image", "inspect", image, "-f", "{{json .Config}}").CombinedOutput()
	if err != nil {
		return config, errors.Wrap(err, string(out))
	}

	if err := json.Unmarshal(bytes.TrimSpace(out), &config); err != nil {
		return config, errors.Wrap(err, "failed to decode image configuration")
	}

	if config.User == "" {
		config.User = "root"
	}
	if config.WorkingDir == "" {
		config.WorkingDir = "/"
	}
	if config.Labels == nil {
		config.Labels = map[string]string{}
	}

	return config, nil
}

func ChownSpec(user string) string {
	if user == "" {
		return "root:root"
	}
	if strings.Contains(user, ":") {
		return user
	}

	return fmt.Sprintf("%s:%s", user, user)
}

// Run runs docker container.
func (c *Client) Run(args []string, config RunConfig) error {
	command := []string{"run", "--rm"}
	for _, volumesFrom := range config.VolumesFrom {
		command = append(command, fmt.Sprintf("--volumes-from=%s", volumesFrom))
	}
	for _, volume := range config.Volumes {
		command = append(command, fmt.Sprintf("--volume=%s", volume))
	}
	for _, env := range config.Env {
		command = append(command, fmt.Sprintf("--env=%s", env))
	}
	if config.EnvFile != "" {
		command = append(command, fmt.Sprintf("--env-file=%s", config.EnvFile))
	}
	if config.User != "" {
		command = append(command, fmt.Sprintf("--user=%s", config.User))
	}
	if config.WorkDir != "" {
		command = append(command, fmt.Sprintf("--workdir=%s", config.WorkDir))
	}
	if config.ClearEntrypoint {
		command = append(command, "--entrypoint=")
	} else if config.Entrypoint != "" {
		command = append(command, fmt.Sprintf("--entrypoint=%s", config.Entrypoint))
	}
	command = append(append(command, config.Image), args...)

	fmt.Fprintf(c.out(), "Running:\n docker %s\n", strings.Join(command, " "))

	// Show run command progress.
	cmd := exec.Command("docker", command...)

	return c.start(cmd, nil)
}

// NewClient creates new docker client.
func NewClient() *Client {
	return &Client{}
}

// WithOutput returns a client that writes command output to stdout and stderr
// instead of the process's own streams.
func (c *Client) WithOutput(stdout io.Writer, stderr io.Writer) *Client {
	return &Client{stdout: stdout, stderr: stderr}
}

func (c *Client) out() io.Writer {
	if c.stdout == nil {
		return os.Stdout
	}
	return c.stdout
}

func (c *Client) errOut() io.Writer {
	if c.stderr == nil {
		return os.Stderr
	}
	return c.stderr
}

// start runs cmd, streaming its output to the client's writers with the given
// values masked.
func (c *Client) start(cmd *exec.Cmd, redactions []string) error {
	return cmdStartVerboseRedactedTo(cmd, redactions, c.out(), c.errOut())
}

func cmdStartVerboseRedactedTo(cmd *exec.Cmd, redactions []string, stdoutOutput io.Writer, stderrOutput io.Writer) error {
	stdoutIn, err := cmd.StdoutPipe()
	if err != nil {
		return errors.WithStack(err)
	}
	stderrIn, err := cmd.StderrPipe()
	if err != nil {
		return errors.WithStack(err)
	}

	var errStdout, errStderr error
	stdout := newRedactWriter(stdoutOutput, redactions)
	stderr := newRedactWriter(stderrOutput, redactions)

	if err := cmd.Start(); err != nil {
		return errors.WithStack(err)
	}

	var copies sync.WaitGroup
	copies.Add(2)
	go func() {
		defer copies.Done()
		_, errStdout = io.Copy(stdout, stdoutIn)
	}()
	go func() {
		defer copies.Done()
		_, errStderr = io.Copy(stderr, stderrIn)
	}()
	copies.Wait()

	errFlushStdout := stdout.Flush()
	errFlushStderr := stderr.Flush()

	if err := cmd.Wait(); err != nil {
		return errors.WithStack(err)
	}
	if errStdout != nil {
		return errors.Wrap(errStdout, "failed to copy command stdout")
	}
	if errStderr != nil {
		return errors.Wrap(errStderr, "failed to copy command stderr")
	}
	if errFlushStdout != nil {
		return errors.Wrap(errFlushStdout, "failed to flush command stdout")
	}
	if errFlushStderr != nil {
		return errors.Wrap(errFlushStderr, "failed to flush command stderr")
	}

	return nil
}

type redactWriter struct {
	w                  io.Writer
	redactions         [][]byte
	maxRedactionLength int
	pending            []byte
}

func newRedactWriter(w io.Writer, redactions []string) *redactWriter {
	unique := make(map[string]struct{}, len(redactions))
	values := make([][]byte, 0, len(redactions))
	for _, value := range redactions {
		if value == "" {
			continue
		}
		if _, ok := unique[value]; ok {
			continue
		}
		unique[value] = struct{}{}
		values = append(values, []byte(value))
	}
	sort.Slice(values, func(i, j int) bool {
		return len(values[i]) > len(values[j])
	})

	maxLength := 0
	if len(values) > 0 {
		maxLength = len(values[0])
	}

	return &redactWriter{
		w:                  w,
		redactions:         values,
		maxRedactionLength: maxLength,
	}
}

func (w *redactWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	w.pending = append(w.pending, p...)
	if err := w.drain(false); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *redactWriter) Flush() error {
	return w.drain(true)
}

func (w *redactWriter) drain(final bool) error {
	if len(w.pending) == 0 {
		return nil
	}
	if len(w.redactions) == 0 {
		if err := writeAll(w.w, w.pending); err != nil {
			return err
		}
		w.clearPending(len(w.pending))
		return nil
	}

	limit := len(w.pending)
	if !final {
		limit -= w.maxRedactionLength - 1
		if limit <= 0 {
			return nil
		}
	}

	var output bytes.Buffer
	consumed := 0
	for consumed < limit {
		matchLength := w.matchLength(w.pending[consumed:])
		if matchLength > 0 {
			output.WriteString("*****")
			consumed += matchLength
			continue
		}
		output.WriteByte(w.pending[consumed])
		consumed++
	}

	if err := writeAll(w.w, output.Bytes()); err != nil {
		return err
	}
	w.clearPending(consumed)
	return nil
}

func (w *redactWriter) matchLength(p []byte) int {
	for _, value := range w.redactions {
		if bytes.HasPrefix(p, value) {
			return len(value)
		}
	}
	return 0
}

func (w *redactWriter) clearPending(consumed int) {
	for i := 0; i < consumed; i++ {
		w.pending[i] = 0
	}
	if consumed == len(w.pending) {
		w.pending = nil
		return
	}
	w.pending = w.pending[consumed:]
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
