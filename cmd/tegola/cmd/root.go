package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/go-spatial/cobra"
	"github.com/go-spatial/tegola/atlas"
	"github.com/go-spatial/tegola/cmd/internal/register"
	cachecmd "github.com/go-spatial/tegola/cmd/tegola/cmd/cache"
	"github.com/go-spatial/tegola/config"
	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/internal/build"
	"github.com/go-spatial/tegola/internal/log"
)

var (
	logLevel   string
	configFile string
	// parsed config
	conf config.Config

	// RequireCache in this instance
	RequireCache bool
)

func init() {
	// root
	RootCmd.PersistentFlags().StringVar(&configFile, "config", "config.toml",
		"path or http url to a config file, or \"-\" for stdin")
	RootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "INFO",
		"set log level to: DEBUG, INFO, WARN, ERROR or SILENT")

	// server
	serverCmd.Flags().StringVarP(&serverPort, "port", "p", ":8080", "port to bind tile server to")
	serverCmd.Flags().BoolVarP(&serverNoCache, "no-cache", "n", false, "turn off the cache")
	serverCmd.Flags().BoolVar(&serverDontClean, "dont-clean", false, "with data files: skip the cleaning of polygons, which is slow on large ones")
	serverCmd.Flags().BoolVar(&serverPrintConfig, "print-config", false, "with data files: print the config written for them and exit")

	RootCmd.AddCommand(serverCmd)
	// cache seed / purge
	cachecmd.Config = &conf
	RootCmd.AddCommand(cachecmd.Cmd)
	// version
	RootCmd.AddCommand(versionCmd)
}

var RootCmd = &cobra.Command{
	Use:   "tegola",
	Short: "tegola is a vector tile server",
	Long: fmt.Sprintf(`tegola is a vector tile server
Version: %v`, build.Version),
	PersistentPreRunE: rootCmdValidatePersistent,
}

func rootCmdValidatePersistent(cmd *cobra.Command, args []string) (err error) {
	requireCache := RequireCache || cachecmd.RequireCache
	cmdName := cmd.CalledAs()
	switch cmdName {
	case "help", "version":
		build.Commands = append(build.Commands, cmdName)
		return nil
	case "serve", "server":
		if len(args) > 0 {
			return initFilesConfig(cmd, args, requireCache, logLevel)
		}
		return initConfig(configFile, requireCache, logLevel)
	default:
		return initConfig(configFile, requireCache, logLevel)
	}
}

// initFilesConfig serves the data files named on the command line with a config written for them.
func initFilesConfig(cmd *cobra.Command, files []string, cacheRequired bool, logLevel string) error {
	if cmd.Flags().Changed("config") {
		return fmt.Errorf("give either --config or data files, not both")
	}
	text, err := configForFiles(files, "", serverDontClean)
	if err != nil {
		return err
	}
	if serverPrintConfig {
		fmt.Print(text)
		os.Exit(0)
	}
	return initConfigFrom(func() (config.Config, error) {
		return config.Parse(strings.NewReader(text), "command line files")
	}, "the command line files", cacheRequired, logLevel)
}

func initConfig(configFile string, cacheRequired bool, logLevel string) (err error) {
	return initConfigFrom(func() (config.Config, error) { return config.Load(configFile) }, configFile, cacheRequired, logLevel)
}

func initConfigFrom(load func() (config.Config, error), configFile string, cacheRequired bool, logLevel string) (err error) {
	// Parse the provided log level; default to INFO if parsing fails.
	lvl := log.ParseLogLevel(logLevel)

	logger := log.NewLogger(lvl).
		WithGroup("tegola").
		With("version", build.Version, "pid", os.Getpid(), "rev", build.GitRevision)

	// set out logger as the new default slog logger
	slog.SetDefault(logger)

	if conf, err = load(); err != nil {
		return err
	}
	if err = conf.Validate(); err != nil {
		return err
	}

	// init our providers
	// but first convert []env.Map -> []dict.Dicter
	provArr := make([]dict.Dicter, len(conf.Providers))
	for i := range provArr {
		provArr[i] = conf.Providers[i]
	}

	providers, err := register.Providers(provArr, conf.Maps)
	if err != nil {
		return fmt.Errorf("could not register providers: %v", err)
	}

	// init our maps
	if err = register.Maps(nil, conf.Maps, providers); err != nil {
		return fmt.Errorf("could not register maps: %v", err)
	}
	if len(conf.Cache) == 0 && cacheRequired {
		return fmt.Errorf("no cache defined in config, please check your config (%v)", configFile)
	}
	if serverNoCache {
		log.Info("Cache explicitly turned off by user via command line")
	} else if len(conf.Cache) > 0 {
		// init cache backends
		cache, err := register.Cache(conf.Cache)
		if err != nil {
			return fmt.Errorf("could not register cache: %v", err)
		}
		if cache != nil {
			atlas.SetCache(cache)
		}
	}
	observer, err := register.Observer(conf.Observer)
	if err != nil {
		return err
	}
	atlas.SetObservability(observer)
	return nil
}
