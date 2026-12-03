package phase

import (
	"context"
	"fmt"
	"slices"

	"github.com/k0sproject/dig"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/version"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

// ValidateFacts performs remote OS detection
type ValidateFacts struct {
	GenericPhase
	SkipDowngradeCheck   bool
	SkipVersionSkewCheck bool
	// RestoreFrom is the path to the backup the cluster is restored from, if any.
	RestoreFrom string
}

// maxKubeletSkew is the number of minor versions a kubelet may be older than
// the kube-apiserver according to the Kubernetes version skew policy.
const maxKubeletSkew = 3

// Title for the phase
func (p *ValidateFacts) Title() string {
	return "Validate facts"
}

// Run the phase
func (p *ValidateFacts) Run(_ context.Context) error {
	if err := p.validateRestore(); err != nil {
		return err
	}

	if err := p.validateDowngrade(); err != nil {
		return err
	}

	if err := p.validateDefaultVersion(); err != nil {
		return err
	}

	if err := p.validateVersionSkew(); err != nil {
		return err
	}

	if err := p.validateNodeLocalLoadBalancing(); err != nil {
		return err
	}

	if err := p.validateWorkerProfiles(); err != nil {
		return err
	}

	if err := p.validateWorkerProfileChanges(); err != nil {
		return err
	}

	// GatherK0sFacts enables dynamic config when the running cluster uses it,
	// which the config validation could not see.
	if err := p.Config.Spec.ValidateHostK0sConfig(); err != nil {
		return err
	}

	p.warnMultipleControllersWithoutLoadBalancer()

	return nil
}

// validateRestore refuses to restore a backup onto a cluster that is already running. Restoring is for
// recreating a cluster from scratch, and it is skipped when k0s is running, which would leave the
// running cluster as it is.
func (p *ValidateFacts) validateRestore() error {
	if p.RestoreFrom == "" {
		return nil
	}

	for _, h := range p.Config.Spec.Hosts.Controllers() {
		if h.Metadata.K0sRunningVersion != nil {
			return fmt.Errorf("%s: k0s is already running, a backup can only be restored to a new cluster: reset the cluster first or apply without --restore-from", h)
		}
	}

	return nil
}

func (p *ValidateFacts) validateDowngrade() error {
	if p.SkipDowngradeCheck {
		return nil
	}

	if p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion == nil || p.Config.Spec.K0s.Version == nil {
		return nil
	}

	if p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion.GreaterThan(p.Config.Spec.K0s.Version) {
		return fmt.Errorf("can't perform a downgrade: %s > %s", p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion, p.Config.Spec.K0s.Version)
	}

	return nil
}

// validateVersionSkew enforces the Kubernetes version skew policy for upgrades:
// the control plane can only be upgraded one minor version at a time, and a
// kubelet may not be more than three minor versions older than the control plane.
// See https://kubernetes.io/releases/version-skew-policy/
func (p *ValidateFacts) validateVersionSkew() error {
	if p.SkipVersionSkewCheck {
		return nil
	}

	target := p.Config.Spec.K0s.Version
	if target == nil {
		return nil
	}

	// The newest version a controller runs after the apply, which is what the kubelets are compared against.
	// It is not always the configured version: a controller with useExistingK0s restarts on its installed binary.
	var controlPlane *version.Version
	for _, h := range p.Config.Spec.Hosts {
		if h.Reset || !h.IsController() {
			continue
		}
		next := postApplyVersion(h, target)
		if next == nil {
			continue
		}
		// A custom k0sBinaryPath is a special case: the version of the supplied binary is not known here and the
		// user is expected to know what they are doing, so the upgrade is always attempted.
		if running := h.Metadata.K0sRunningVersion; running != nil && h.K0sBinaryPath == "" {
			if skew, ok := minorVersionSkew(running, next); ok && skew > 1 {
				return controllerVersionSkewError(h, running, next)
			}
		}
		if controlPlane == nil || next.GreaterThan(controlPlane) {
			controlPlane = next
		}
	}
	if controlPlane == nil {
		controlPlane = target
	}

	for _, h := range p.Config.Spec.Hosts {
		// Workers are upgraded to the configured version in the same apply, except when k0sctl uses the
		// existing k0s binary, which then decides the version the worker runs after the apply.
		if h.Reset || h.IsController() || !h.UseExistingK0s || h.Metadata.K0sRunningVersion == nil {
			continue
		}
		next := postApplyVersion(h, target)
		if skew, ok := minorVersionSkew(next, controlPlane); ok && skew > maxKubeletSkew {
			log.Warnf("%s: the worker will run %s because useExistingK0s is set, which is more than %d minor versions older than the control plane version %s and not supported by the kubernetes version skew policy", h, next, maxKubeletSkew, controlPlane)
		}
	}

	return nil
}

// controllerVersionSkewError is the error for a controller upgrade from running to next that skips a minor version.
func controllerVersionSkewError(h *cluster.Host, running, next *version.Version) error {
	return fmt.Errorf("%s: can't upgrade the controller from %s to %s: the kubernetes control plane can only be upgraded one minor version at a time, upgrade to v%d.%d first or use --disable-version-skew-check to skip this check", h, running, next, running.Segments()[0], running.Segments()[1]+1)
}

// postApplyVersion returns the k0s version the host runs after the apply. Without useExistingK0s, that is
// target. With useExistingK0s, k0sctl only restarts a host that is marked for upgrade, and then it restarts
// on the installed binary; any other host keeps running its current version.
func postApplyVersion(h *cluster.Host, target *version.Version) *version.Version {
	if !h.UseExistingK0s {
		return target
	}
	if h.Metadata.NeedsUpgrade && h.Metadata.K0sBinaryVersion != nil {
		return h.Metadata.K0sBinaryVersion
	}
	return h.Metadata.K0sRunningVersion
}

// minorVersionSkew returns how many minor versions target is ahead of running.
// It returns false when the major versions differ.
func minorVersionSkew(running, target *version.Version) (int, bool) {
	r, t := running.Segments(), target.Segments()
	if r[0] != t[0] {
		return 0, false
	}
	return t[1] - r[1], true
}

func (p *ValidateFacts) validateDefaultVersion() error {
	// Only check when running with a defaulted version
	if !p.Config.Spec.K0s.Metadata.VersionDefaulted {
		return nil
	}

	// Installing a fresh latest is ok
	if p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion == nil {
		return nil
	}

	// Upgrading should not be performed if the config version was defaulted
	if p.Config.Spec.K0s.Version.GreaterThan(p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion) {
		log.Warnf("spec.k0s.version was automatically defaulted to %s but the cluster is running %s", p.Config.Spec.K0s.Version, p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion)
		log.Warnf("to perform an upgrade, set the k0s version in the configuration explicitly")
		p.Config.Spec.K0s.Version = p.Config.Spec.K0sLeader().Metadata.K0sRunningVersion
		for _, h := range p.Config.Spec.Hosts {
			h.Metadata.NeedsUpgrade = false
		}
	}

	return nil
}

func (p *ValidateFacts) validateNodeLocalLoadBalancing() error {
	if p.Config == nil || p.Config.Spec == nil || p.Config.Spec.K0s == nil {
		return nil
	}

	single := p.Config.Spec.Hosts.Find(func(h *cluster.Host) bool {
		return h.Role == "single"
	})
	if single == nil {
		return nil
	}

	if nodeLocalLoadBalancingEnabled(p.Config.Spec.K0s.Config) {
		return fmt.Errorf("spec.k0s.config.network.nodeLocalLoadBalancing.enabled cannot be true when %s has role 'single'", single)
	}

	return nil
}

func nodeLocalLoadBalancingEnabled(k0sConfig dig.Mapping) bool {
	enabled, ok := k0sConfig.Dig("spec", "network", "nodeLocalLoadBalancing", "enabled").(bool)
	return ok && enabled
}

// builtInWorkerProfiles are the worker profiles that k0s creates without them
// being defined in spec.workerProfiles of the k0s config.
var builtInWorkerProfiles = []string{"default", "default-windows"}

// validateWorkerProfiles checks that the worker profile set in the profile field
// of a host is built into k0s or defined in the k0s configuration of every
// controller. Any controller can become the leader that serves the worker
// profiles, so each one must define it.
//
// With dynamic config, k0sctl only sets the cluster wide configuration when it
// initializes a new cluster. A running cluster has its worker profiles in its
// ClusterConfig, which k0sctl does not read, and a restored cluster gets them
// from the backup, so neither is checked.
func (p *ValidateFacts) validateWorkerProfiles() error {
	hosts := p.Config.Spec.Hosts.Filter(func(h *cluster.Host) bool {
		return !h.Reset && h.Profile != ""
	})
	if len(hosts) == 0 {
		return nil
	}

	// The install flags can enable dynamic config on a new leader before
	// InitializeK0s sets spec.k0s.dynamicConfig.
	if p.Config.Spec.DynamicConfigEnabled() {
		leader := p.Config.Spec.K0sLeader()
		if p.RestoreFrom != "" || (leader != nil && leader.Metadata.K0sRunningVersion != nil) {
			log.Debug("skipping the worker profile check: with dynamic config, the worker profiles are in the cluster's ClusterConfig")
			return nil
		}
	}

	baseConfig, err := p.effectiveK0sConfig()
	if err != nil {
		return err
	}

	controllers := p.Config.Spec.Hosts.Filter(func(h *cluster.Host) bool {
		return h.IsController() && !h.Reset
	})

	for _, h := range hosts {
		if slices.Contains(builtInWorkerProfiles, h.Profile) {
			continue
		}
		if !slices.Contains(workerProfileNames(baseConfig), h.Profile) && !slices.ContainsFunc(controllers, hasHostK0sConfig) {
			return fmt.Errorf("%s: worker profile %q is not defined in spec.k0s.config.spec.workerProfiles", h, h.Profile)
		}
		for _, c := range controllers {
			if !slices.Contains(workerProfileNames(controllerK0sConfig(c, baseConfig)), h.Profile) {
				return fmt.Errorf("%s: worker profile %q is not defined in the k0s config of %s", h, h.Profile, c)
			}
		}
	}

	return nil
}

// validateWorkerProfileChanges refuses to change the worker profile of a host
// that runs k0s when the k0s version is too old to reinstall it, because the
// change would be ignored. The Reinstall phase runs only when the configured
// version supports k0s install --force, and each host needs a binary that
// supports it. A host with useExistingK0s keeps its installed binary.
func (p *ValidateFacts) validateWorkerProfileChanges() error {
	target := p.Config.Spec.K0s.Version
	if target == nil {
		return nil
	}

	for _, h := range p.Config.Spec.Hosts {
		if h.Reset || h.Metadata.K0sRunningVersion == nil || h.InstallFlags.Include("--profile") {
			continue
		}
		running := h.Metadata.K0sStatusArgs.GetValue("--profile")
		if running == h.Profile {
			continue
		}
		v := target
		if h.UseExistingK0s && h.Metadata.K0sBinaryVersion != nil && h.Metadata.K0sBinaryVersion.LessThan(v) {
			v = h.Metadata.K0sBinaryVersion
		}
		if v.LessThan(cluster.K0sForceFlagSince) {
			return fmt.Errorf("%s: changing the worker profile from %q to %q is not supported in k0s version %s, it requires %s or later", h, running, h.Profile, v, cluster.K0sForceFlagSince)
		}
	}

	return nil
}

// hasHostK0sConfig reports whether the host has a k0s.config override.
func hasHostK0sConfig(h *cluster.Host) bool {
	return h.K0s != nil && len(h.K0s.Config) > 0
}

// controllerK0sConfig returns the k0s config of a controller. It merges the
// k0s.config override of the host over the base config the same way as
// ConfigureK0s: lists are replaced and a null clears a value.
func controllerK0sConfig(h *cluster.Host, baseConfig dig.Mapping) dig.Mapping {
	if !hasHostK0sConfig(h) {
		return baseConfig
	}
	cfg := baseConfig.Dup()
	cfg.Merge(h.K0s.Config, dig.WithOverwrite(), dig.WithNillify())
	return cfg
}

// workerProfileNames returns the names of the worker profiles defined in
// spec.workerProfiles of the k0s config.
func workerProfileNames(k0sConfig dig.Mapping) []string {
	profiles, _ := k0sConfig.Dig("spec", "workerProfiles").([]any)
	names := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		if m, ok := profile.(dig.Mapping); ok {
			if name := m.DigString("name"); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// effectiveK0sConfig returns the k0s configuration the controllers end up with.
func (p *ValidateFacts) effectiveK0sConfig() (dig.Mapping, error) {
	return effectiveK0sConfig(p.Config)
}

// effectiveK0sConfig returns the k0s configuration the controllers end up with. It is chosen the
// same way as in ConfigureK0s: when spec.k0s.config is left out, the configuration that is already
// on the leader is kept.
func effectiveK0sConfig(config *v1beta1.Cluster) (dig.Mapping, error) {
	if len(config.Spec.K0s.Config) > 0 {
		return config.Spec.K0s.Config, nil
	}

	leader := config.Spec.K0sLeader()
	if leader == nil || leader.Metadata.K0sExistingConfig == "" {
		return config.Spec.K0s.Config, nil
	}

	existing := make(dig.Mapping)
	if err := yaml.Unmarshal([]byte(leader.Metadata.K0sExistingConfig), &existing); err != nil {
		return nil, fmt.Errorf("unmarshal existing k0s config: %w", err)
	}

	return existing, nil
}

// warnMultipleControllersWithoutLoadBalancer warns when there is more than one
// controller but nothing in the configuration points at a load balancer in front
// of them. Without one, the kubeconfig and the workers use the address of a single
// controller, so the cluster is not highly available.
func (p *ValidateFacts) warnMultipleControllersWithoutLoadBalancer() {
	if p.Config == nil || p.Config.Spec == nil || p.Config.Spec.K0s == nil {
		return
	}

	controllers := p.Config.Spec.Hosts.Controllers()
	if len(controllers) < 2 {
		return
	}

	k0sConfig, err := p.effectiveK0sConfig()
	if err != nil {
		log.Debugf("skipping the load balancer check: %v", err)
		return
	}

	if k0sConfig.DigString("spec", "api", "externalAddress") != "" {
		return
	}
	if nodeLocalLoadBalancingEnabled(k0sConfig) {
		return
	}
	if len((&cluster.Spec{K0s: &cluster.K0s{Config: k0sConfig}}).CPLBVIPs()) > 0 {
		return
	}

	log.Warnf("the configuration has %d controllers but no load balancer: spec.k0s.config.spec.api.externalAddress is not set and neither node-local nor control plane load balancing is enabled", len(controllers))
	log.Warnf("the kubeconfig and the workers will use the address of a single controller, so the cluster will not be highly available")
}
