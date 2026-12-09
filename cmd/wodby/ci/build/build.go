package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/wodby/wodby-cli/internal/parallel"
	"github.com/wodby/wodby-cli/pkg/cicache"
	"github.com/wodby/wodby-cli/pkg/docker"
	"github.com/wodby/wodby-cli/pkg/types"

	"github.com/pkg/errors"
)

type options struct {
	from            string
	to              string
	dockerfile      string
	services        []string
	buildArgs       []string
	buildArgEnvVars []string
	cacheBackend    string
	cacheDir        string
	cacheRef        string
	cacheMode       string
	cacheFrom       []string
	cacheTo         []string
	allowUnmanaged  bool
	parallel        int
}

// Where the Dockerfile used for a service build came from. The first two are
// author-provided, so the resulting image is only guaranteed to derive from the
// service image if the author built FROM it.
const (
	dockerfileSourceFlag    = "flag"
	dockerfileSourceContext = "context"
	dockerfileSourceService = "service"
	dockerfileSourceDefault = "default"
)

var opts options

const DefaultDockerignore = `.git
.gitignore
.dockerignore
.wodby-ci-cache`

const DefaultDockerfileTpl = `ARG WODBY_BASE_IMAGE
FROM ${WODBY_BASE_IMAGE}
ARG COPY_FROM
ARG COPY_TO
COPY --chown={{.DefaultUserOwnership}} ${COPY_FROM} ${COPY_TO}`

var v = viper.New()

var Cmd = &cobra.Command{
	Use:   "build [OPTIONS] [SERVICE]...",
	Short: "Build images",
	PreRunE: func(cmd *cobra.Command, args []string) error {
		opts.services = args
		v.SetConfigFile(filepath.Join(viper.GetString("ci_config_path")))
		err := v.ReadInConfig()
		if err != nil {
			return errors.WithStack(err)
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		config := new(types.Config)
		err := v.Unmarshal(config)
		if err != nil {
			return errors.WithStack(err)
		}

		logger := log.WithField("stage", "build")
		log.SetOutput(os.Stdout)
		if viper.GetBool("verbose") {
			log.SetLevel(log.DebugLevel)
		}

		var appServiceBuildConfigs []*types.AppServiceBuildConfig
		if len(opts.services) > 0 {
			logger.Info("Validating services")
			for _, svc := range opts.services {
				found := false
				for _, appServiceBuildConfig := range config.AppBuild.Config.Services {
					if svc == appServiceBuildConfig.Name {
						found = true
						appServiceBuildConfigs = append(appServiceBuildConfigs, appServiceBuildConfig)
						break
					}
				}
				if !found {
					return errors.New(fmt.Sprintf("Couldn't find service %s", svc))
				}
			}
		} else {
			logger.Info("No services specified, trying to build all services")
			for _, appServiceBuildConfig := range config.AppBuild.Config.Services {
				appServiceBuildConfigs = append(appServiceBuildConfigs, appServiceBuildConfig)
			}
		}
		appServiceBuildConfigs = prioritizeMainService(appServiceBuildConfigs)

		context := config.Context
		if config.DataContainer != "" {
			fmt.Println("Synchronizing data container")

			context = dataContainerContextPath(config.DataContainer)
			if err := os.RemoveAll(context); err != nil {
				return errors.WithStack(err)
			}
			output, err := exec.Command(
				"docker",
				"cp",
				fmt.Sprintf("%s:%s", config.DataContainer, dataContainerWorkingDirContents(config.WorkingDir)),
				context,
			).CombinedOutput()
			if err != nil {
				return errors.Wrap(err, string(output))
			}
		}

		names := make([]string, len(appServiceBuildConfigs))
		for i, appServiceBuildConfig := range appServiceBuildConfigs {
			names[i] = appServiceBuildConfig.Name
		}
		limit := buildLimit(opts.parallel, len(appServiceBuildConfigs), opts.dockerfile)
		if limit > 1 {
			logger.Infof("Building %d services, up to %d at a time", len(names), limit)
		}

		built := make([]types.BuiltService, len(appServiceBuildConfigs))
		err = parallel.Run(names, limit, os.Stdout, os.Stderr, func(i int, stdout io.Writer, stderr io.Writer) error {
			service, err := buildService(config, context, appServiceBuildConfigs[i], docker.NewClient().WithOutput(stdout, stderr), stdout)
			if err != nil {
				return err
			}
			built[i] = service
			return nil
		})
		if err != nil {
			return errors.WithStack(err)
		}
		// Keep the services in build order, whichever finished first.
		config.BuiltServices = append(config.BuiltServices, built...)

		content, err := json.MarshalIndent(config, "", "    ")
		if err != nil {
			return errors.WithStack(err)
		}
		err = os.WriteFile(filepath.Join(viper.GetString("ci_config_path")), content, 0600)
		if err != nil {
			return errors.WithStack(err)
		}

		return nil
	},
}

// buildLimit is how many services may build at once. With --dockerfile every
// service shares one Dockerfile and one temporary .dockerignore, which
// concurrent builds would overwrite, so those builds run one at a time.
func buildLimit(requested int, services int, dockerfileOverride string) int {
	if dockerfileOverride != "" {
		return 1
	}

	return parallel.Limit(requested, services)
}

// buildService builds one service's image and reports what was built. It writes
// its progress to out, and dockerClient carries the matching output writers, so
// several services can build at the same time without mixing their logs.
func buildService(config *types.Config, context string, appServiceBuildConfig *types.AppServiceBuildConfig, dockerClient *docker.Client, out io.Writer) (types.BuiltService, error) {
	serviceLogger := log.New()
	serviceLogger.SetOutput(out)
	serviceLogger.SetLevel(log.GetLevel())
	serviceLogger.SetFormatter(log.StandardLogger().Formatter)
	logger := serviceLogger.WithField("stage", "build")

	var dockerfile string
	var dockerfileSource string

	buildArgs := make(map[string]string)
	var redactValues []string
	// A service can narrow the build to a subdirectory of the context, so
	// the flags give the roots and the service gives the path within them.
	buildArgs["COPY_FROM"] = joinCopyPath(opts.from, appServiceBuildConfig.CopySubdir)
	buildArgs["WODBY_BASE_IMAGE"] = appServiceBuildConfig.Image
	buildFiles := newBuildFiles(context, appServiceBuildConfig.Name, opts.dockerfile)
	cacheFrom, cacheTo, err := resolveCacheOptions(config, appServiceBuildConfig.Name, opts)
	if err != nil {
		return types.BuiltService{}, errors.WithStack(err)
	}

	for _, buildArg := range opts.buildArgs {
		name, value, err := parseBuildArg(buildArg)
		if err != nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
		buildArgs[name] = value
	}
	for _, envName := range opts.buildArgEnvVars {
		value, ok := os.LookupEnv(envName)
		if !ok {
			return types.BuiltService{}, errors.Errorf("environment variable %s is not set", envName)
		}
		buildArgs[envName] = value
	}

	if opts.dockerfile != "" {
		dockerfileSource = dockerfileSourceFlag
		fmt.Fprintln(out, "Using specified Dockerfile")
		d, err := os.ReadFile(buildFiles.dockerfilePath)
		if err != nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
		dockerfile = string(d)
		if err := addDockerfileBuildArgs(buildArgs, dockerfile, appServiceBuildConfig, joinCopyPath(opts.to, appServiceBuildConfig.CopySubdir), logger, &redactValues); err != nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
	} else if fileExists(buildFiles.dockerfilePath) {
		dockerfileSource = dockerfileSourceContext
		fmt.Fprintf(out, "Using Dockerfile from context: %s\n", buildFiles.dockerfilePath)
		d, err := os.ReadFile(buildFiles.dockerfilePath)
		if err != nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
		dockerfile = string(d)
		if err := addDockerfileBuildArgs(buildArgs, dockerfile, appServiceBuildConfig, joinCopyPath(opts.to, appServiceBuildConfig.CopySubdir), logger, &redactValues); err != nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
	} else {
		if appServiceBuildConfig.Dockerfile != nil {
			dockerfileSource = dockerfileSourceService
			fmt.Fprintln(out, "Dockerfile provided by app service")
			dockerfile = *appServiceBuildConfig.Dockerfile
			if err := addDockerfileBuildArgs(buildArgs, dockerfile, appServiceBuildConfig, joinCopyPath(opts.to, appServiceBuildConfig.CopySubdir), logger, &redactValues); err != nil {
				return types.BuiltService{}, errors.WithStack(err)
			}
		} else {
			dockerfileSource = dockerfileSourceDefault
			fmt.Fprintln(out, "No Dockerfile provided by app service, using the default")
			buildArgs["COPY_TO"] = joinCopyPath(opts.to, appServiceBuildConfig.CopySubdir)
			// Replace default image user in dockerfile template.
			defaultUser, err := dockerClient.GetImageDefaultUser(appServiceBuildConfig.Image)
			if err != nil {
				return types.BuiltService{}, errors.WithStack(err)
			}
			t, err := template.New("Dockerfile").Parse(DefaultDockerfileTpl)
			if err != nil {
				return types.BuiltService{}, errors.WithStack(err)
			}
			data := struct{ DefaultUserOwnership string }{DefaultUserOwnership: docker.ChownSpec(defaultUser)}
			var tpl bytes.Buffer
			if err := t.Execute(&tpl, data); err != nil {
				return types.BuiltService{}, errors.WithStack(err)
			}
			dockerfile = tpl.String()
		}
	}

	var dockerignore string
	if appServiceBuildConfig.Dockerignore != nil {
		fmt.Fprintln(out, ".dockerignore provided by app service")
		dockerignore = *appServiceBuildConfig.Dockerignore
	} else {
		fmt.Fprintln(out, "No .dockerignore provided by app service, using default")
		dockerignore = DefaultDockerignore
	}

	var cleanUpDockerfile bool
	if !fileExists(buildFiles.dockerfilePath) {
		cleanUpDockerfile = true
		fmt.Fprintf(out, "Creating temporary Dockerfile: %s\n", buildFiles.dockerfilePath)
		err = os.WriteFile(buildFiles.dockerfilePath, []byte(dockerfile), 0600)
		if err != nil {
			_ = os.Remove(buildFiles.dockerfilePath)
			return types.BuiltService{}, errors.WithStack(err)
		}
	}
	cleanUpDockerignore, err := ensureTemporaryDockerignore(buildFiles, dockerignore, out)
	if err != nil {
		if cleanUpDockerfile {
			_ = os.Remove(buildFiles.dockerfilePath)
		}
		return types.BuiltService{}, errors.WithStack(err)
	}

	tag := appBuildImageTag(config, appServiceBuildConfig.Name)
	err = dockerClient.Build(docker.BuildConfig{
		Dockerfile:   buildFiles.dockerfilePath,
		Tags:         []string{tag},
		Context:      context,
		BuildArgs:    buildArgs,
		CacheFrom:    cacheFrom,
		CacheTo:      cacheTo,
		Load:         true,
		RedactValues: redactValues,
	})
	buildErr := err
	unmanaged := false
	// Recorded so a later investigation can tell which Dockerfile produced
	// the image and whether it changed between builds. Only an
	// author-provided path is meaningful; a Wodby-provided Dockerfile is
	// written to a temporary file whose name carries no information.
	var reportedDockerfilePath string
	if authoredDockerfile(dockerfileSource) {
		reportedDockerfilePath = buildFiles.dockerfilePath
	}
	dockerfileHash := dockerfileContentHash(dockerfile)
	if buildErr == nil && authoredDockerfile(dockerfileSource) {
		derived, err := imageDerivedFrom(dockerClient, appServiceBuildConfig.Image, tag)
		if err != nil {
			buildErr = err
		} else if !derived {
			if !opts.allowUnmanaged {
				buildErr = unmanagedImageError(buildFiles.dockerfilePath, appServiceBuildConfig.Image)
			} else {
				unmanaged = true
				fmt.Fprintf(out,
					"WARNING: %s is not built FROM %s. Wodby will stop tracking service image versions for %s.\n",
					buildFiles.dockerfilePath, appServiceBuildConfig.Image, appServiceBuildConfig.Name,
				)
			}
		}
	}
	built := types.BuiltService{
		Name:           appServiceBuildConfig.Name,
		Image:          tag,
		Unmanaged:      unmanaged,
		DockerfilePath: reportedDockerfilePath,
		DockerfileHash: dockerfileHash,
	}

	cleanUpDockerignoreErr := cleanUpDockerignore()
	if cleanUpDockerfile {
		fmt.Fprintln(out, "Cleaning up dockerfile")
		if err := os.Remove(buildFiles.dockerfilePath); err != nil && buildErr == nil && cleanUpDockerignoreErr == nil {
			return types.BuiltService{}, errors.WithStack(err)
		}
	}
	if buildErr != nil {
		return types.BuiltService{}, errors.WithStack(buildErr)
	}
	if cleanUpDockerignoreErr != nil {
		return types.BuiltService{}, errors.WithStack(cleanUpDockerignoreErr)
	}

	return built, nil
}

// appBuildImageTag keeps the human-facing launch number while including the
// unique app-build ID so parallel workflows for one service cannot overwrite
// each other's registry tag.
func appBuildImageTag(config *types.Config, serviceName string) string {
	return fmt.Sprintf(
		"%s/%s:%s-%d-%s",
		config.AppBuild.Config.RegistryHost,
		config.AppBuild.Config.RegistryRepository,
		serviceName,
		config.AppBuild.Number,
		config.AppBuild.ID.String(),
	)
}

// authoredDockerfile reports whether the Dockerfile came from the repository
// rather than from Wodby. Only those need a base image check: a service-provided
// or generated Dockerfile always builds FROM the service image.
// dockerfileContentHash hashes the Dockerfile that produced the image, whatever
// its source, so builds stay comparable across a change of Dockerfile.
func dockerfileContentHash(dockerfile string) string {
	if dockerfile == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(dockerfile))

	return "sha256:" + hex.EncodeToString(sum[:])
}

// joinCopyPath places a service's copy subdirectory under the root given by the
// --from/--to flags. An empty subdirectory leaves the root untouched, which is
// the default whole-context build.
func joinCopyPath(root string, subdir string) string {
	if subdir == "" {
		if root == "" {
			return "."
		}

		return root
	}
	if root == "" {
		root = "."
	}

	return path.Join(root, subdir)
}

func authoredDockerfile(source string) bool {
	return source == dockerfileSourceFlag || source == dockerfileSourceContext
}

// imageDerivedFrom reports whether builtImage was built FROM baseImage. Docker
// reuses a parent's layers verbatim, so a derived image carries the parent's
// layer list as a prefix of its own. Comparing layers rather than scanning the
// Dockerfile for "FROM ${WODBY_BASE_IMAGE}" keeps multi-stage builds working and
// still catches a Dockerfile that uses the service image only in a build stage
// it later discards.
func imageDerivedFrom(c *docker.Client, baseImage string, builtImage string) (bool, error) {
	// The build pulled the base image only if the Dockerfile actually referenced
	// it, so make sure it is present before inspecting.
	if err := c.Pull(baseImage); err != nil {
		return false, errors.WithStack(err)
	}
	base, err := c.GetImageLayers(baseImage)
	if err != nil {
		return false, errors.WithStack(err)
	}
	built, err := c.GetImageLayers(builtImage)
	if err != nil {
		return false, errors.WithStack(err)
	}
	return layersDerivedFrom(base, built), nil
}

// layersDerivedFrom reports whether built starts with every layer of base, in
// order. An empty base means nothing can be verified, so it is not a match.
func layersDerivedFrom(base []string, built []string) bool {
	if len(base) == 0 || len(built) < len(base) {
		return false
	}
	for i, layer := range base {
		if built[i] != layer {
			return false
		}
	}

	return true
}

func unmanagedImageError(dockerfilePath string, baseImage string) error {
	return errors.Errorf(`the image built from %s is not based on the service image %s

Build FROM the service image so this app service keeps receiving service image updates:

    ARG WODBY_BASE_IMAGE
    FROM ${WODBY_BASE_IMAGE}

In a multi-stage build the final stage must be the one that uses it.

Use --allow-unmanaged-image to build anyway. Wodby will stop tracking the service
image version for this app service.`, dockerfilePath, baseImage)
}

func containsString(s []string, e string) bool {
	for _, a := range s {
		if a == e {
			return true
		}
	}
	return false
}

func dataContainerContextPath(dataContainer string) string {
	return fmt.Sprintf("/tmp/wodby-build-%s", dataContainer)
}

func dataContainerWorkingDirContents(workingDir string) string {
	cleaned := path.Clean(workingDir)
	if cleaned == "." || cleaned == "/" {
		return "/."
	}

	return cleaned + "/."
}

func prioritizeMainService(services []*types.AppServiceBuildConfig) []*types.AppServiceBuildConfig {
	for i, service := range services {
		if service.Main {
			if i == 0 {
				return services
			}

			ordered := make([]*types.AppServiceBuildConfig, 0, len(services))
			ordered = append(ordered, service)
			ordered = append(ordered, services[:i]...)
			ordered = append(ordered, services[i+1:]...)

			return ordered
		}
	}

	return services
}

type tempBuildFiles struct {
	dockerfileName   string
	dockerfilePath   string
	dockerignoreName string
	dockerignorePath string
}

func newBuildFiles(context string, serviceName string, dockerfileOverride string) tempBuildFiles {
	dockerfilePath := filepath.Join(context, fmt.Sprintf("%s_Dockerfile", serviceName))
	if dockerfileOverride != "" {
		dockerfilePath = filepath.Join(context, dockerfileOverride)
	}
	dockerfileName := filepath.Base(dockerfilePath)
	dockerignoreName := fmt.Sprintf("%s.dockerignore", dockerfileName)

	return tempBuildFiles{
		dockerfileName:   dockerfileName,
		dockerfilePath:   dockerfilePath,
		dockerignoreName: dockerignoreName,
		dockerignorePath: filepath.Join(filepath.Dir(dockerfilePath), dockerignoreName),
	}
}

func addDockerfileBuildArgs(buildArgs map[string]string, dockerfile string, appServiceBuildConfig *types.AppServiceBuildConfig, copyTo string, logger *log.Entry, redactValues *[]string) error {
	// Pass build args from dockerfile.
	argNames := dockerfileArgNames(dockerfile)
	logger.Debugf("Found %d ARGs in Dockerfile", len(argNames))
	for _, argName := range argNames {
		logger.Debugf("Arg name: %s", argName)
		if !containsString([]string{"COPY_FROM", "WODBY_BASE_IMAGE"}, argName) {
			if argName == "COPY_TO" {
				buildArgs["COPY_TO"] = copyTo
			} else {
				for _, arg := range appServiceBuildConfig.Args {
					logger.Debugf("Build arg %s", arg.Name)
					if argName == arg.Name {
						if arg.Secret {
							value, ok := os.LookupEnv(arg.Name)
							if !ok {
								return errors.Errorf("secret build arg %s requires environment variable %s", arg.Name, arg.Name)
							}
							buildArgs[argName] = ""
							*redactValues = append(*redactValues, value)
						} else {
							buildArgs[argName] = arg.Value
						}
					}
				}
			}
		}
	}

	return nil
}

func dockerfileArgNames(dockerfile string) []string {
	var argNames []string
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 || !strings.EqualFold(fields[0], "ARG") {
			continue
		}

		argName := fields[1]
		if idx := strings.Index(argName, "="); idx >= 0 {
			argName = argName[:idx]
		}
		if argName != "" {
			argNames = append(argNames, argName)
		}
	}

	return argNames
}

func fileExists(filePath string) bool {
	_, err := os.Stat(filePath)
	return err == nil
}

func ensureTemporaryDockerignore(files tempBuildFiles, fallback string, out io.Writer) (func() error, error) {
	original, err := os.ReadFile(files.dockerignorePath)
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	content := string(original)
	mode := os.FileMode(0600)
	if existed {
		info, err := os.Stat(files.dockerignorePath)
		if err != nil {
			return nil, err
		}
		mode = info.Mode().Perm()
	} else {
		content = fmt.Sprintf("%s\n%s\n%s", fallback, files.dockerfileName, files.dockerignoreName)
	}

	if !dockerignoreContains(content, cicache.DirectoryName) {
		content = strings.TrimRight(content, "\n") + "\n" + cicache.DirectoryName + "\n"
	}
	if existed && content == string(original) {
		return func() error { return nil }, nil
	}

	fmt.Fprintf(out, "Preparing temporary .dockerignore: %s\n", files.dockerignorePath)
	if err := os.WriteFile(files.dockerignorePath, []byte(content), mode); err != nil {
		return nil, err
	}

	return func() error {
		fmt.Fprintf(out, "Restoring .dockerignore: %s\n", files.dockerignorePath)
		if existed {
			return os.WriteFile(files.dockerignorePath, original, mode)
		}
		return os.Remove(files.dockerignorePath)
	}, nil
}

func dockerignoreContains(content, entry string) bool {
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == entry {
			return true
		}
	}
	return false
}

func parseBuildArg(raw string) (string, string, error) {
	parts := strings.SplitN(raw, "=", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", "", errors.Errorf("invalid build arg %q, expected NAME=VALUE", raw)
	}

	return parts[0], parts[1], nil
}

func resolveCacheOptions(config *types.Config, serviceName string, opts options) ([]string, []string, error) {
	if len(opts.cacheFrom) != 0 || len(opts.cacheTo) != 0 {
		return opts.cacheFrom, opts.cacheTo, nil
	}

	backend := opts.cacheBackend
	if backend == "" {
		backend = "auto"
	}

	mode := opts.cacheMode
	if mode == "" {
		mode = "max"
	}

	switch backend {
	case "none":
		return nil, nil, nil
	case "auto":
		if opts.cacheDir != "" {
			return localCacheOptions(opts.cacheDir, mode), localCacheDestinations(opts.cacheDir, mode), nil
		}
		if config.DataContainer != "" {
			ref := cacheRef(config, serviceName, opts.cacheRef)
			return registryCacheOptions(ref, mode), registryCacheDestinations(ref, mode), nil
		}
		return nil, nil, nil
	case "local":
		dir := opts.cacheDir
		if dir == "" {
			dir = ".buildx-cache"
		}
		return localCacheOptions(dir, mode), localCacheDestinations(dir, mode), nil
	case "registry":
		ref := cacheRef(config, serviceName, opts.cacheRef)
		return registryCacheOptions(ref, mode), registryCacheDestinations(ref, mode), nil
	default:
		return nil, nil, errors.Errorf("unsupported cache backend %q", backend)
	}
}

func cacheRef(config *types.Config, serviceName string, explicitRef string) string {
	if explicitRef != "" {
		return explicitRef
	}
	return fmt.Sprintf("%s/%s:%s-buildcache", config.AppBuild.Config.RegistryHost, config.AppBuild.Config.RegistryRepository, serviceName)
}

func localCacheOptions(dir string, mode string) []string {
	return []string{fmt.Sprintf("type=local,src=%s", dir)}
}

func localCacheDestinations(dir string, mode string) []string {
	return []string{fmt.Sprintf("type=local,dest=%s,mode=%s", dir, mode)}
}

func registryCacheOptions(ref string, mode string) []string {
	return []string{fmt.Sprintf("type=registry,ref=%s", ref)}
}

func registryCacheDestinations(ref string, mode string) []string {
	return []string{fmt.Sprintf("type=registry,ref=%s,mode=%s", ref, mode)}
}

func init() {
	Cmd.Flags().StringVar(&opts.from, "from", ".", "Relative path to codebase")
	Cmd.Flags().StringVar(&opts.to, "to", ".", "Codebase destination path in container")
	Cmd.Flags().StringVarP(&opts.dockerfile, "dockerfile", "f", "", "Relative path to dockerfile")
	Cmd.Flags().BoolVar(&opts.allowUnmanaged, "allow-unmanaged-image", false, "Allow an image that is not built FROM the service image. Wodby stops tracking service image versions for it")
	Cmd.Flags().StringArrayVar(&opts.buildArgs, "build-arg", nil, "Additional build argument in the 'NAME=VALUE' format. Repeatable")
	Cmd.Flags().StringArrayVar(&opts.buildArgEnvVars, "build-arg-env", nil, "Environment variable name to forward as a docker build argument. Repeatable")
	Cmd.Flags().StringVar(&opts.cacheBackend, "cache-backend", "auto", "Build cache backend: auto, local, registry, none")
	Cmd.Flags().StringVar(&opts.cacheDir, "cache-dir", "", "Build cache directory for local backend")
	Cmd.Flags().StringVar(&opts.cacheRef, "cache-ref", "", "Build cache reference for registry backend")
	Cmd.Flags().StringVar(&opts.cacheMode, "cache-mode", "max", "Build cache export mode")
	Cmd.Flags().StringArrayVar(&opts.cacheFrom, "cache-from", nil, "Additional buildx cache source. Repeatable")
	Cmd.Flags().StringArrayVar(&opts.cacheTo, "cache-to", nil, "Additional buildx cache destination. Repeatable")
	Cmd.Flags().IntVar(&opts.parallel, "parallel", 0, "Maximum number of services to build at once. 0 builds up to one service per CPU, 1 builds them one after another")
}
