package phase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	gopath "path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/k0sproject/dig"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/k0sctl/pkg/node"
	"github.com/k0sproject/k0sctl/pkg/retry"
	"github.com/k0sproject/rig/v2/sh"
	"github.com/k0sproject/version"
	"github.com/sergi/go-diff/diffmatchpatch"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

// "k0s default-config" was replaced with "k0s config create" in v1.23.1+k0s.0
var configCreateSince = version.MustParse("v1.23.1+k0s.0")

const (
	configSourceExisting int = iota
	configSourceDefault
	configSourceProvided
	configSourceNodeConfig
)

// ConfigureK0s writes the k0s configuration to host k0s config dir
type ConfigureK0s struct {
	GenericPhase
	leader        *cluster.Host
	configSource  int
	newBaseConfig dig.Mapping
	hosts         cluster.Hosts
}

// Title returns the phase title
func (p *ConfigureK0s) Title() string {
	return "Configure k0s"
}

// Prepare the phase
func (p *ConfigureK0s) Prepare(config *v1beta1.Cluster) error {
	p.Config = config
	p.leader = p.Config.Spec.K0sLeader()

	if len(p.Config.Spec.K0s.Config) > 0 {
		log.Debug("using provided k0s config")
		p.configSource = configSourceProvided
		p.newBaseConfig = p.Config.Spec.K0s.Config.Dup()
	} else if p.leader.Metadata.K0sExistingConfig != "" {
		log.Debug("using existing k0s config")
		p.configSource = configSourceExisting
		p.newBaseConfig = make(dig.Mapping)
		err := yaml.Unmarshal([]byte(p.leader.Metadata.K0sExistingConfig), &p.newBaseConfig)
		if err != nil {
			return fmt.Errorf("failed to unmarshal existing k0s config: %w", err)
		}
	} else {
		log.Debug("using generated default k0s config")
		p.configSource = configSourceDefault
		cfg, err := p.generateDefaultConfig()
		if err != nil {
			return fmt.Errorf("failed to generate default k0s config: %w", err)
		}
		p.newBaseConfig = make(dig.Mapping)
		err = yaml.Unmarshal([]byte(cfg), &p.newBaseConfig)
		if err != nil {
			return fmt.Errorf("failed to unmarshal default k0s config: %w", err)
		}
	}

	sans := sansFrom(p.newBaseConfig)

	for i, c := range p.Config.Spec.Hosts.Controllers() {
		if c.Reset {
			continue
		}

		// keep dedicated SANs list per controller,
		// to avoid k0s config regeneration and k0scontroller restarts
		// when adding new CP node to the cluster
		log.Debugf("building spec.api.sans for controller %d (%s)", i+1, c.Address())

		// store sans to config
		controllerBaseConfig := p.newBaseConfig.Dup()
		controllerBaseConfig.DigMapping("spec", "api")["sans"] = p.controllerSans(sans, c)

		cfgNew, err := p.configFor(c, controllerBaseConfig)
		if err != nil {
			return fmt.Errorf("failed to build k0s config for %s: %w", c, err)
		}
		if err := p.validateConfigWithTempFile(c, cfgNew); err != nil {
			return err
		}

		cfgA := make(map[string]any)
		cfgB := make(map[string]any)
		if err := yaml.Unmarshal([]byte(cfgNew), &cfgA); err != nil {
			return fmt.Errorf("failed to unmarshal new config: %w", err)
		}
		if err := yaml.Unmarshal([]byte(c.Metadata.K0sExistingConfig), &cfgB); err != nil {
			return fmt.Errorf("failed to unmarshal existing config: %w", err)
		}
		cfgAString, err := yaml.Marshal(cfgA)
		if err != nil {
			return fmt.Errorf("failed to marshal new config: %w", err)
		}
		cfgBString, err := yaml.Marshal(cfgB)
		if err != nil {
			return fmt.Errorf("failed to marshal existing config: %w", err)
		}

		if bytes.Equal(cfgAString, cfgBString) {
			log.Debugf("%s: configuration will not change", c)
			continue
		}

		log.Debugf("%s: configuration will change", c)
		c.Metadata.K0sNewConfig = cfgNew
		p.hosts = append(p.hosts, c)
	}

	return nil
}

// DryRun prints the actions that would be taken
func (p *ConfigureK0s) DryRun(_ context.Context) error {
	for _, h := range p.hosts {
		p.DryMsgf(h, "write k0s configuration to %s", h.Configurer.K0sConfigPath())
		switch p.configSource {
		case configSourceDefault:
			p.DryMsg(h, "k0s configuration is based on a generated k0s default configuration")
		case configSourceExisting:
			p.DryMsgf(h, "k0s configuration is based on an existing k0s configuration found on %s", p.Config.Spec.K0sLeader())
		case configSourceProvided:
			p.DryMsg(h, "k0s configuration is based on spec.k0s.config in k0sctl config")
		case configSourceNodeConfig:
			p.DryMsg(h, "k0s configuration is a generated node specific config for dynamic config clusters")
		}

		dmp := diffmatchpatch.New()
		diffs := dmp.DiffMain(h.Metadata.K0sExistingConfig, h.Metadata.K0sNewConfig, false)
		p.DryMsgf(h, "configuration changes:\n%s", dmp.DiffPrettyText(diffs))

		if h.Metadata.K0sRunningVersion != nil && !h.Metadata.NeedsUpgrade {
			p.DryMsg(h, Colorize.BrightRed("restart the k0s service").String())
		}
	}
	return nil
}

// ShouldRun is true when there are controllers to configure
func (p *ConfigureK0s) ShouldRun() bool {
	return len(p.hosts) > 0
}

func (p *ConfigureK0s) generateDefaultConfig() (string, error) {
	log.Debugf("%s: generating default configuration", p.leader)
	var cmd string
	if p.leader.Metadata.K0sBinaryVersion.GreaterThanOrEqual(configCreateSince) {
		cmd = p.leader.Configurer.K0sCmdf("config create --data-dir=%s", p.leader.K0sDataDir())
	} else {
		cmd = p.leader.Configurer.K0sCmdf("default-config")
	}

	cfg, err := p.leader.Sudo().ExecOutput(cmd)
	if err != nil {
		return "", err
	}

	return cfg, nil
}

// Run the phase
func (p *ConfigureK0s) Run(ctx context.Context) error {
	controllers := p.Config.Spec.Hosts.Controllers().Filter(func(h *cluster.Host) bool {
		return !h.Reset && len(h.Metadata.K0sNewConfig) > 0
	})

	return p.configureControllers(ctx, controllers, p.installConfig, p.restartK0s)
}

// configureControllers installs the new configuration on every controller and
// then restarts the ones that need it. The install and restart functions are
// parameters so that the ordering guarantees below can be tested without a
// remote host.
func (p *ConfigureK0s) configureControllers(ctx context.Context, controllers cluster.Hosts, install, restart func(context.Context, *cluster.Host) error) error {
	var mu sync.Mutex
	installed := make(map[*cluster.Host]struct{}, len(controllers))

	// Installing the configuration file does not disrupt a running controller,
	// so it can happen on every host at once.
	installErr := p.parallelDo(ctx, controllers, func(ctx context.Context, h *cluster.Host) error {
		if err := install(ctx, h); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		installed[h] = struct{}{}
		return nil
	})

	// A host that received the new configuration but was never restarted keeps
	// running the old one, and the next apply reads the file back as the
	// existing config and considers the host unchanged, so it would never
	// restart. Restart what did get installed even when another host failed,
	// and report the installation failure afterwards.
	pending := controllers.Filter(func(h *cluster.Host) bool {
		_, ok := installed[h]
		return ok
	})

	// Restarting is disruptive. With embedded etcd, restarting every controller
	// at once loses quorum, so restart them one at a time and wait for each to
	// report ready before touching the next, the same way UpgradeControllers
	// does it.
	//
	// Hosts.Each returns the callback error as-is, unlike the parallel helpers
	// which prefix it with the host, so name the host here.
	restartErr := controllersNeedingRestart(pending).Each(ctx, func(ctx context.Context, h *cluster.Host) error {
		if err := restart(ctx, h); err != nil {
			return fmt.Errorf("%s: %w", h, err)
		}
		return nil
	})

	return errors.Join(installErr, restartErr)
}

// controllersNeedingRestart returns the hosts that must be restarted for a new
// configuration to take effect. Hosts that are not running k0s yet get started
// by a later phase, and hosts pending an upgrade are restarted by
// UpgradeControllers, which already serializes and gates on readiness.
func controllersNeedingRestart(controllers cluster.Hosts) cluster.Hosts {
	return controllers.Filter(func(h *cluster.Host) bool {
		return h.Metadata.K0sRunningVersion != nil && !h.Metadata.NeedsUpgrade
	})
}

// sansFrom returns spec.api.sans of the given config as a []string.
func sansFrom(cfg dig.Mapping) []string {
	var sans []string
	switch oldsans := cfg.Dig("spec", "api", "sans").(type) {
	case []any:
		for _, v := range oldsans {
			if s, ok := v.(string); ok {
				sans = append(sans, s)
			}
		}
		log.Tracef("converted sans from %T to []string", oldsans)
	case []string:
		sans = append(sans, oldsans...)
		log.Tracef("sans was readily %T", oldsans)
	default:
		// do nothing - config does not contain any existing SANs
	}
	return sans
}

// controllerSans returns the spec.api.sans for a controller.
//
// When the base config is the leader's existing config, the base sans include
// the addresses that were added only for the leader. Passing those on would
// change the config of every other controller on the next apply and restart
// them, so they are only kept for controllers that already have them.
func (p *ConfigureK0s) controllerSans(base []string, h *cluster.Host) []string {
	if p.configSource != configSourceExisting || h == p.leader {
		return hostsSans(base, h)
	}

	leaderAddrs := []string{p.leader.Address()}
	if p.leader.PrivateAddress != "" {
		leaderAddrs = append(leaderAddrs, p.leader.PrivateAddress)
	}
	existing := existingSans(h)
	base = slices.DeleteFunc(slices.Clone(base), func(s string) bool {
		return slices.Contains(leaderAddrs, s) && !slices.Contains(existing, s)
	})
	return hostsSans(base, h)
}

// existingSans returns spec.api.sans from the host's existing k0s config.
func existingSans(h *cluster.Host) []string {
	if h.Metadata.K0sExistingConfig == "" {
		return nil
	}
	cfg := make(dig.Mapping)
	if err := yaml.Unmarshal([]byte(h.Metadata.K0sExistingConfig), &cfg); err != nil {
		log.Debugf("%s: failed to parse existing k0s config for sans: %v", h, err)
		return nil
	}
	return sansFrom(cfg)
}

// hostsSans returns a dedicated copy of the base sans extended with the
// host's own addresses.
func hostsSans(sans []string, host *cluster.Host) []string {
	out := make([]string, len(sans))
	copy(out, sans)
	if !slices.Contains(out, host.Address()) {
		out = append(out, host.Address())
	}
	if host.PrivateAddress != "" && !slices.Contains(out, host.PrivateAddress) {
		out = append(out, host.PrivateAddress)
	}
	return out
}

func requiresIPv6NodeLocalAPIAddress(cfg dig.Mapping) bool {
	if cfg == nil {
		return false
	}
	if !strings.EqualFold(cfg.DigString("spec", "network", "primaryAddressFamily"), "ipv6") {
		return false
	}
	if enabled, ok := cfg.Dig("spec", "network", "nodeLocalLoadBalancing", "enabled").(bool); ok && enabled {
		return true
	}
	return false
}

// validateConfigWithTempFile writes cfg to a temporary file on the host,
// runs k0s config validation against it and removes the file afterwards.
func (p *ConfigureK0s) validateConfigWithTempFile(c *cluster.Host, cfg string) error {
	tempConfigPath, err := c.Sudo().FS().CreateTemp("", "")
	if err != nil {
		return fmt.Errorf("failed to create temporary file for config: %w", err)
	}
	defer func() {
		if err := c.Sudo().FS().Remove(tempConfigPath); err != nil {
			log.Warnf("%s: failed to delete temporary file %s: %s", c, tempConfigPath, err)
		}
	}()

	if err := c.Sudo().FS().WriteFile(tempConfigPath, []byte(cfg), 0o600); err != nil {
		return err
	}

	// Prepare has no ctx; the Prepare interface takes only *v1beta1.Cluster.
	// TODO: thread a real ctx if the Prepare interface ever takes a context.
	return p.validateConfig(context.Background(), c, tempConfigPath)
}

func (p *ConfigureK0s) validateConfig(ctx context.Context, h *cluster.Host, configPath string) error {
	log.Infof("%s: validating configuration", h)

	if h.Metadata.K0sBinaryTempFile != "" {
		oldK0sBinaryPath := h.K0sInstallLocation()
		h.Configurer.SetPath("K0sBinaryPath", h.Metadata.K0sBinaryTempFile)
		defer func() {
			h.Configurer.SetPath("K0sBinaryPath", oldK0sBinaryPath)
		}()
	}

	var stderrBuf bytes.Buffer
	proc := h.Sudo().Proc(p.buildConfigValidateCommand(h, configPath))
	proc.Stderr = &stderrBuf
	waiter, err := proc.Start(ctx)
	if err != nil {
		return fmt.Errorf("can't run spec.k0s.config validation: %w", err)
	}
	if err := waiter.Wait(); err != nil {
		return fmt.Errorf("spec.k0s.config validation failed: %w (%s)", err, stderrBuf.String())
	}

	return nil
}

func (p *ConfigureK0s) buildConfigValidateCommand(h *cluster.Host, configPath string) string {
	if p.Config.Spec.K0s.Version.GreaterThanOrEqual(configCreateSince) {
		cmd := h.Configurer.K0sCmdf(`config validate --config="%s"`, configPath)
		if fg := h.InstallFlags.GetValue("--feature-gates"); fg != "" {
			cmd += fmt.Sprintf(" --feature-gates=%s", sh.Quote(fg))
			log.Debugf("%s: added --feature-gates from installFlags to config validation: %s", h, cmd)
		}
		return cmd
	}
	log.Debugf("%s: using legacy config validation command", h)
	return h.Configurer.K0sCmdf(`validate config --config "%s"`, configPath)
}

func (p *ConfigureK0s) installConfig(_ context.Context, h *cluster.Host) error {
	path := h.K0sConfigPath()
	if h.Sudo().FS().FileExist(path) {
		if ok, _ := h.Sudo().FS().FileContains(path, " generated-by-k0sctl"); !ok {
			newpath := path + ".old"
			log.Warnf("%s: an existing config was found and will be backed up as %s", h, newpath)
			if err := h.Sudo().FS().Rename(path, newpath); err != nil {
				return err
			}
		}
	}

	log.Debugf("%s: writing k0s configuration", h)
	tempConfigPath, err := h.Sudo().FS().CreateTemp("", "")
	if err != nil {
		return fmt.Errorf("failed to create temporary file for config: %w", err)
	}

	if err := h.Sudo().FS().WriteFile(tempConfigPath, []byte(h.Metadata.K0sNewConfig), 0o600); err != nil {
		return err
	}

	log.Infof("%s: installing new configuration", h)
	configPath := h.K0sConfigPath()
	configDir := gopath.Dir(configPath)

	if !h.Sudo().FS().FileExist(configDir) {
		if err := h.Sudo().FS().MkdirAll(configDir, 0o750); err != nil {
			return fmt.Errorf("failed to create k0s configuration directory: %w", err)
		}
	}

	if err := h.Sudo().FS().Rename(tempConfigPath, configPath); err != nil {
		return fmt.Errorf("failed to install k0s configuration: %w", err)
	}
	if err := chmodWithMode(h, configPath, fs.FileMode(0o600)); err != nil {
		log.Debugf("%s: failed to chmod configuration file %s: %v", h, configPath, err)
	}

	return nil
}

// restartK0s restarts a single controller and waits until it serves traffic
// again. Callers must invoke this one host at a time to keep etcd quorum.
func (p *ConfigureK0s) restartK0s(ctx context.Context, h *cluster.Host) error {
	log.Infof("%s: restarting k0s service", h)
	svc, err := h.Sudo().Service(h.K0sServiceName())
	if err != nil {
		return fmt.Errorf("get service %s: %w", h.K0sServiceName(), err)
	}
	if err := svc.Restart(ctx); err != nil {
		return err
	}

	log.Infof("%s: waiting for k0s service to start", h)
	if err := retry.WithDefaultTimeout(ctx, node.ServiceRunningFunc(h, h.K0sServiceName())); err != nil {
		return fmt.Errorf("wait for k0s service start: %w", err)
	}

	// A running service is not the same as a ready controller. Moving on while
	// the api server is still coming up would stack another restart on top of a
	// cluster that has not recovered from the previous one yet.
	log.Infof("%s: waiting for the controller to become ready", h)
	err = retry.WithDefaultTimeout(ctx, func(_ context.Context) error {
		out, err := h.Sudo().ExecOutput(h.Configurer.KubectlCmdf(h, h.K0sDataDir(), "get --raw='/readyz?verbose=true'"))
		if err != nil {
			return fmt.Errorf("readiness endpoint reports %q: %w", out, err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("controller did not reach ready state: %w", err)
	}

	return nil
}

func (p *ConfigureK0s) configFor(h *cluster.Host, hostBaseConfig dig.Mapping) (string, error) {
	var cfg dig.Mapping

	if p.Config.Spec.K0s.DynamicConfig {
		if h == p.leader && h.Metadata.K0sRunningVersion == nil {
			log.Debugf("%s: leader will get a full config on initialize ", h)
			cfg = hostBaseConfig
		} else {
			log.Debugf("%s: using a stripped down config for dynamic config", h)
			// NodeConfig shares its mappings with spec.k0s.config, so copy it
			// before changing it for this host.
			nodeConfig := p.Config.Spec.K0s.NodeConfig()
			cfg = nodeConfig.Dup()
		}
	} else {
		cfg = hostBaseConfig
	}

	if h.K0s != nil && len(h.K0s.Config) > 0 {
		log.Debugf("%s: merging host k0s config over the cluster k0s config", h)
		// WithNillify lets an explicit null in the host config clear a
		// cluster value.
		baseSans := sansFrom(cfg)
		cfg.Merge(h.K0s.Config, dig.WithOverwrite(), dig.WithNillify())
		// The merge replaces lists. Add the host sans to the computed ones
		// instead, so the host keeps its own addresses. A null still clears
		// them.
		switch h.K0s.Config.Dig("spec", "api", "sans").(type) {
		case []any, []string:
			sans := baseSans
			for _, s := range sansFrom(h.K0s.Config) {
				if !slices.Contains(sans, s) {
					sans = append(sans, s)
				}
			}
			cfg.DigMapping("spec", "api")["sans"] = sans
		}
	}

	var addr string

	if h.PrivateAddress != "" {
		addr = h.PrivateAddress
	} else {
		addr = h.Address()
	}

	if cfg.DigString("spec", "api", "address") == "" {
		forceAddress := false
		if onlyBindAddr, ok := cfg.Dig("spec", "api", "onlyBindToAddress").(bool); ok && onlyBindAddr {
			forceAddress = true
		}
		if !forceAddress && requiresIPv6NodeLocalAPIAddress(cfg) {
			forceAddress = true
		}
		if forceAddress {
			cfg.DigMapping("spec", "api")["address"] = addr
		}
	}

	if p.Config.StorageType() == "etcd" {
		// A host peerAddress is kept as is. A null or empty one asks for the
		// automatic address, the same one Host.EtcdPeerAddress returns.
		var hostPeerAddress any
		hostPeerAddressSet := false
		if h.K0s != nil {
			if etcd, ok := h.K0s.Config.Dig("spec", "storage", "etcd").(dig.Mapping); ok {
				hostPeerAddress, hostPeerAddressSet = etcd["peerAddress"]
			}
		}
		keepHostPeerAddress := hostPeerAddressSet && hostPeerAddress != nil && hostPeerAddress != ""
		if !keepHostPeerAddress && (hostPeerAddressSet || cfg.Dig("spec", "storage", "etcd", "peerAddress") != nil || h.PrivateAddress != "") {
			cfg.DigMapping("spec", "storage", "etcd")["peerAddress"] = addr
		}
	}

	if _, ok := cfg["apiVersion"]; !ok {
		cfg["apiVersion"] = "k0s.k0sproject.io/v1beta1"
	}

	if _, ok := cfg["kind"]; !ok {
		cfg["kind"] = "ClusterConfig"
	}

	c, err := yaml.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("# generated-by-k0sctl %s\n%s", time.Now().Format(time.RFC3339), c), nil
}
