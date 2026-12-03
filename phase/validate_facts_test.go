package phase

import (
	"context"
	"testing"

	"github.com/k0sproject/dig"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1/cluster"
	"github.com/k0sproject/version"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func TestValidateNodeLocalLoadBalancing(t *testing.T) {
	baseConfig := &v1beta1.Cluster{
		Spec: &cluster.Spec{
			Hosts: cluster.Hosts{{Role: "single"}},
			K0s:   &cluster.K0s{Config: dig.Mapping{}},
		},
	}

	p := &ValidateFacts{GenericPhase: GenericPhase{Config: baseConfig}}

	t.Run("fails when enabled on single", func(t *testing.T) {
		baseConfig.Spec.K0s.Config["spec"] = dig.Mapping{
			"network": dig.Mapping{
				"nodeLocalLoadBalancing": dig.Mapping{
					"enabled": true,
				},
			},
		}
		err := p.validateNodeLocalLoadBalancing()
		require.ErrorContains(t, err, "spec.k0s.config.network.nodeLocalLoadBalancing.enabled")
	})

	t.Run("passes when disabled on single", func(t *testing.T) {
		baseConfig.Spec.K0s.Config["spec"] = dig.Mapping{
			"network": dig.Mapping{
				"nodeLocalLoadBalancing": dig.Mapping{
					"enabled": false,
				},
			},
		}
		require.NoError(t, p.validateNodeLocalLoadBalancing())
	})

	t.Run("passes when not single", func(t *testing.T) {
		baseConfig.Spec.Hosts[0].Role = "controller"
		baseConfig.Spec.K0s.Config["spec"] = dig.Mapping{
			"network": dig.Mapping{
				"nodeLocalLoadBalancing": dig.Mapping{
					"enabled": true,
				},
			},
		}
		require.NoError(t, p.validateNodeLocalLoadBalancing())
	})
}

func TestValidateVersionSkew(t *testing.T) {
	newPhase := func(target string, hosts ...*cluster.Host) *ValidateFacts {
		return &ValidateFacts{GenericPhase: GenericPhase{Config: &v1beta1.Cluster{
			Spec: &cluster.Spec{
				Hosts: hosts,
				K0s:   &cluster.K0s{Version: version.MustParse(target)},
			},
		}}}
	}
	running := func(role, v string) *cluster.Host {
		return &cluster.Host{Role: role, Metadata: cluster.HostMetadata{K0sRunningVersion: version.MustParse(v)}}
	}

	t.Run("allows a one minor version upgrade", func(t *testing.T) {
		p := newPhase("v1.31.1+k0s.0", running("controller", "v1.30.5+k0s.0"), running("worker", "v1.30.5+k0s.0"))
		require.NoError(t, p.validateVersionSkew())
	})

	t.Run("allows patch upgrades and fresh installs", func(t *testing.T) {
		p := newPhase("v1.31.2+k0s.0", running("controller", "v1.31.1+k0s.0"), &cluster.Host{Role: "controller"})
		require.NoError(t, p.validateVersionSkew())
	})

	t.Run("blocks a controller upgrade that skips a minor version", func(t *testing.T) {
		for _, role := range []string{"controller", "controller+worker", "single"} {
			p := newPhase("v1.32.0+k0s.0", running(role, "v1.30.5+k0s.0"))
			err := p.validateVersionSkew()
			require.ErrorContains(t, err, "one minor version at a time", role)
			require.ErrorContains(t, err, "upgrade to v1.31 first", role)
		}
	})

	t.Run("does not block a controller with a custom k0sBinaryPath", func(t *testing.T) {
		h := running("controller", "v1.30.5+k0s.0")
		h.K0sBinaryPath = "/local/path/to/k0s"
		require.NoError(t, newPhase("v1.32.0+k0s.0", h).validateVersionSkew())
	})

	t.Run("allows workers to skip minor versions", func(t *testing.T) {
		p := newPhase("v1.32.0+k0s.0", running("controller", "v1.31.5+k0s.0"), running("worker", "v1.29.5+k0s.0"))
		require.NoError(t, p.validateVersionSkew())
	})

	t.Run("ignores hosts that are being reset", func(t *testing.T) {
		h := running("controller", "v1.29.5+k0s.0")
		h.Reset = true
		p := newPhase("v1.32.0+k0s.0", running("controller", "v1.31.5+k0s.0"), h)
		require.NoError(t, p.validateVersionSkew())
	})

	t.Run("uses the installed binary of a controller with useExistingK0s", func(t *testing.T) {
		// The configured version is one minor ahead, but the controller restarts on the installed v1.32 binary.
		h := running("controller", "v1.30.5+k0s.0")
		h.UseExistingK0s = true
		h.Metadata.NeedsUpgrade = true
		h.Metadata.K0sBinaryVersion = version.MustParse("v1.32.0+k0s.0")
		err := newPhase("v1.31.1+k0s.0", h).validateVersionSkew()
		require.ErrorContains(t, err, "from v1.30.5+k0s.0 to v1.32.0+k0s.0")

		// An installed binary one minor ahead is fine, even if the configured version is further ahead.
		h.Metadata.K0sBinaryVersion = version.MustParse("v1.31.1+k0s.0")
		require.NoError(t, newPhase("v1.32.0+k0s.0", h).validateVersionSkew())
	})

	t.Run("checks a worker with useExistingK0s against its installed binary", func(t *testing.T) {
		// The worker runs an old version, but its installed binary is within the supported skew, so there is
		// nothing to warn about; the check only warns and never fails for workers.
		h := running("worker", "v1.27.5+k0s.0")
		h.UseExistingK0s = true
		h.Metadata.NeedsUpgrade = true
		h.Metadata.K0sBinaryVersion = version.MustParse("v1.31.0+k0s.0")
		target := version.MustParse("v1.32.0+k0s.0")
		require.NoError(t, newPhase(target.String(), running("controller", "v1.31.5+k0s.0"), h).validateVersionSkew())
		require.True(t, postApplyVersion(h, target).Equal(version.MustParse("v1.31.0+k0s.0")))
	})

	t.Run("warns about a useExistingK0s worker too far behind a controller that restarts on its installed binary", func(t *testing.T) {
		hook := logtest.NewGlobal()
		t.Cleanup(func() { log.StandardLogger().ReplaceHooks(make(log.LevelHooks)) })

		// The configured version stays at v1.34, but the controller restarts on its installed v1.35 binary,
		// which leaves the v1.31 worker four minor versions behind.
		c := running("controller", "v1.34.5+k0s.0")
		c.UseExistingK0s = true
		c.Metadata.NeedsUpgrade = true
		c.Metadata.K0sBinaryVersion = version.MustParse("v1.35.0+k0s.0")
		w := running("worker", "v1.31.5+k0s.0")
		w.UseExistingK0s = true
		require.NoError(t, newPhase("v1.34.5+k0s.0", c, w).validateVersionSkew())
		require.Len(t, hook.AllEntries(), 1)
		require.Equal(t, log.WarnLevel, hook.LastEntry().Level)
		require.Contains(t, hook.LastEntry().Message, "older than the control plane version v1.35.0+k0s.0")

		// Three minor versions behind is within the policy
		hook.Reset()
		w.Metadata.K0sRunningVersion = version.MustParse("v1.32.5+k0s.0")
		require.NoError(t, newPhase("v1.34.5+k0s.0", c, w).validateVersionSkew())
		require.Empty(t, hook.AllEntries())
	})

	t.Run("ignores the installed binary of a host with useExistingK0s that is not restarted", func(t *testing.T) {
		h := running("controller", "v1.30.5+k0s.0")
		h.UseExistingK0s = true
		h.Metadata.K0sBinaryVersion = version.MustParse("v1.32.0+k0s.0")
		require.NoError(t, newPhase("v1.30.5+k0s.0", h).validateVersionSkew())
	})

	t.Run("can be skipped", func(t *testing.T) {
		p := newPhase("v1.32.0+k0s.0", running("controller", "v1.30.5+k0s.0"))
		p.SkipVersionSkewCheck = true
		require.NoError(t, p.validateVersionSkew())
	})
}

func TestValidateFactsRun_VersionSkewWithUseExistingK0s(t *testing.T) {
	newPhase := func(defaulted bool) *ValidateFacts {
		h := &cluster.Host{Role: "controller", UseExistingK0s: true, Metadata: cluster.HostMetadata{
			K0sRunningVersion: version.MustParse("v1.30.5+k0s.0"),
			K0sBinaryVersion:  version.MustParse("v1.32.0+k0s.0"),
			NeedsUpgrade:      true,
		}}
		k0s := &cluster.K0s{Version: version.MustParse("v1.33.0+k0s.0")}
		k0s.Metadata.VersionDefaulted = defaulted
		return &ValidateFacts{GenericPhase: GenericPhase{Config: &v1beta1.Cluster{
			Spec: &cluster.Spec{Hosts: cluster.Hosts{h}, K0s: k0s},
		}}}
	}

	t.Run("blocks a restart on an installed binary that skips a minor version", func(t *testing.T) {
		require.ErrorContains(t, newPhase(false).Run(context.Background()), "from v1.30.5+k0s.0 to v1.32.0+k0s.0")
	})

	t.Run("allows a defaulted version that keeps the host on its running version", func(t *testing.T) {
		// The defaulted version is reset to the running version and the host is no longer upgraded,
		// so it is not restarted on the installed binary.
		require.NoError(t, newPhase(true).Run(context.Background()))
	})
}

func TestValidateRestore(t *testing.T) {
	newPhase := func(restoreFrom string, hosts ...*cluster.Host) *ValidateFacts {
		return &ValidateFacts{
			GenericPhase: GenericPhase{Config: &v1beta1.Cluster{Spec: &cluster.Spec{Hosts: hosts, K0s: &cluster.K0s{}}}},
			RestoreFrom:  restoreFrom,
		}
	}
	running := func(role string) *cluster.Host {
		h := &cluster.Host{Role: role}
		h.Metadata.K0sRunningVersion = version.MustParse("v1.33.1+k0s.0")
		return h
	}

	t.Run("fresh cluster", func(t *testing.T) {
		require.NoError(t, newPhase("backup.tar.gz", &cluster.Host{Role: "controller"}, &cluster.Host{Role: "worker"}).validateRestore())
	})

	t.Run("running controller", func(t *testing.T) {
		err := newPhase("backup.tar.gz", &cluster.Host{Role: "controller"}, running("controller+worker")).validateRestore()
		require.ErrorContains(t, err, "k0s is already running, a backup can only be restored to a new cluster")
	})

	t.Run("running worker only", func(t *testing.T) {
		require.NoError(t, newPhase("backup.tar.gz", &cluster.Host{Role: "controller"}, running("worker")).validateRestore())
	})

	t.Run("no restore", func(t *testing.T) {
		require.NoError(t, newPhase("", running("controller")).validateRestore())
	})
}

func TestWarnMultipleControllersWithoutLoadBalancer(t *testing.T) {
	controllers := func(n int) cluster.Hosts {
		var hosts cluster.Hosts
		for range n {
			hosts = append(hosts, &cluster.Host{Role: "controller"})
		}
		return append(hosts, &cluster.Host{Role: "worker"})
	}
	warnings := func(hosts cluster.Hosts, k0sConfig dig.Mapping) int {
		hook := logtest.NewLocal(log.StandardLogger())
		defer hook.Reset()
		p := &ValidateFacts{GenericPhase: GenericPhase{Config: &v1beta1.Cluster{Spec: &cluster.Spec{Hosts: hosts, K0s: &cluster.K0s{Config: k0sConfig}}}}}
		p.warnMultipleControllersWithoutLoadBalancer()
		n := 0
		for _, e := range hook.AllEntries() {
			if e.Level == log.WarnLevel {
				n++
			}
		}
		return n
	}

	t.Run("one controller", func(t *testing.T) {
		require.Zero(t, warnings(controllers(1), dig.Mapping{}))
	})

	t.Run("multiple controllers without a load balancer", func(t *testing.T) {
		require.NotZero(t, warnings(controllers(3), dig.Mapping{}))
	})

	t.Run("external address", func(t *testing.T) {
		cfg := dig.Mapping{"spec": dig.Mapping{"api": dig.Mapping{"externalAddress": "lb.example.com"}}}
		require.Zero(t, warnings(controllers(3), cfg))
	})

	t.Run("node-local load balancing", func(t *testing.T) {
		cfg := dig.Mapping{"spec": dig.Mapping{"network": dig.Mapping{"nodeLocalLoadBalancing": dig.Mapping{"enabled": true}}}}
		require.Zero(t, warnings(controllers(3), cfg))
	})

	t.Run("control plane load balancing", func(t *testing.T) {
		cfg := dig.Mapping{"spec": dig.Mapping{"network": dig.Mapping{"controlPlaneLoadBalancing": dig.Mapping{
			"enabled": true,
			"type":    "Keepalived",
			"keepalived": dig.Mapping{
				"vrrpInstances": []any{dig.Mapping{"virtualIPs": []any{"10.0.0.100/24"}}},
			},
		}}}}
		require.Zero(t, warnings(controllers(3), cfg))
	})

	// k0s defaults an unset controlPlaneLoadBalancing type to Keepalived
	t.Run("control plane load balancing without a type", func(t *testing.T) {
		cfg := dig.Mapping{"spec": dig.Mapping{"network": dig.Mapping{"controlPlaneLoadBalancing": dig.Mapping{
			"enabled": true,
			"keepalived": dig.Mapping{
				"vrrpInstances": []any{dig.Mapping{"virtualIPs": []any{"10.0.0.100/24"}}},
			},
		}}}}
		require.Zero(t, warnings(controllers(3), cfg))
	})

	// When spec.k0s.config is left out, the configuration that is already on the leader is kept
	t.Run("existing configuration", func(t *testing.T) {
		withExisting := func(existing string) cluster.Hosts {
			hosts := controllers(3)
			hosts[0].Metadata.K0sExistingConfig = existing
			return hosts
		}

		t.Run("with a load balancer", func(t *testing.T) {
			require.Zero(t, warnings(withExisting("spec:\n  api:\n    externalAddress: lb.example.com\n"), nil))
		})

		t.Run("without a load balancer", func(t *testing.T) {
			require.NotZero(t, warnings(withExisting("spec:\n  api:\n    address: 10.0.0.1\n"), nil))
		})

		t.Run("replaced by a provided configuration", func(t *testing.T) {
			cfg := dig.Mapping{"spec": dig.Mapping{"api": dig.Mapping{"address": "10.0.0.1"}}}
			require.NotZero(t, warnings(withExisting("spec:\n  api:\n    externalAddress: lb.example.com\n"), cfg))
		})

		t.Run("unreadable", func(t *testing.T) {
			require.Zero(t, warnings(withExisting("spec: ["), nil))
		})
	})
}

func TestValidateWorkerProfiles(t *testing.T) {
	profiles := func(names ...string) dig.Mapping {
		var list []any
		for _, name := range names {
			list = append(list, dig.Mapping{"name": name, "values": dig.Mapping{"maxPods": 200}})
		}
		return dig.Mapping{"spec": dig.Mapping{"workerProfiles": list}}
	}
	newPhase := func(k0sConfig dig.Mapping, hosts ...*cluster.Host) *ValidateFacts {
		return &ValidateFacts{GenericPhase: GenericPhase{Config: &v1beta1.Cluster{Spec: &cluster.Spec{
			Hosts: append(cluster.Hosts{{Role: "controller"}}, hosts...),
			K0s:   &cluster.K0s{Config: k0sConfig},
		}}}}
	}
	worker := func(profile string) *cluster.Host {
		return &cluster.Host{Role: "worker", Profile: profile}
	}
	const notDefined = `worker profile "other" is not defined in spec.k0s.config.spec.workerProfiles`

	t.Run("defined profile", func(t *testing.T) {
		require.NoError(t, newPhase(profiles("custom", "other"), worker("custom"), worker("other")).validateWorkerProfiles())
	})

	t.Run("undefined profile", func(t *testing.T) {
		require.ErrorContains(t, newPhase(profiles("custom"), worker("custom"), worker("other")).validateWorkerProfiles(), notDefined)
	})

	t.Run("built-in profiles", func(t *testing.T) {
		require.NoError(t, newPhase(nil, worker("default"), worker("default-windows")).validateWorkerProfiles())
	})

	t.Run("no profile", func(t *testing.T) {
		require.NoError(t, newPhase(nil, worker("")).validateWorkerProfiles())
	})

	t.Run("reset host", func(t *testing.T) {
		h := worker("other")
		h.Reset = true
		require.NoError(t, newPhase(profiles("custom"), h).validateWorkerProfiles())
	})

	// When spec.k0s.config is left out, the configuration that is already on the leader is kept
	t.Run("existing configuration", func(t *testing.T) {
		withExisting := func(k0sConfig dig.Mapping, existing string) *ValidateFacts {
			p := newPhase(k0sConfig, worker("other"))
			p.Config.Spec.Hosts[0].Metadata.K0sExistingConfig = existing
			return p
		}

		t.Run("with the profile", func(t *testing.T) {
			require.NoError(t, withExisting(nil, "spec:\n  workerProfiles:\n  - name: other\n").validateWorkerProfiles())
		})

		t.Run("without the profile", func(t *testing.T) {
			require.ErrorContains(t, withExisting(nil, "spec:\n  workerProfiles:\n  - name: custom\n").validateWorkerProfiles(), notDefined)
		})

		t.Run("replaced by a provided configuration", func(t *testing.T) {
			require.ErrorContains(t, withExisting(profiles("custom"), "spec:\n  workerProfiles:\n  - name: other\n").validateWorkerProfiles(), notDefined)
		})

		t.Run("unreadable", func(t *testing.T) {
			require.ErrorContains(t, withExisting(nil, "spec: [").validateWorkerProfiles(), "unmarshal existing k0s config")
		})
	})

	// With dynamic config, the leader only gets the full configuration when it initializes a new cluster
	t.Run("dynamic config", func(t *testing.T) {
		newDynamic := func() *ValidateFacts {
			p := newPhase(profiles("custom"), worker("other"))
			p.Config.Spec.K0s.DynamicConfig = true
			return p
		}

		t.Run("new cluster", func(t *testing.T) {
			require.ErrorContains(t, newDynamic().validateWorkerProfiles(), notDefined)
		})

		t.Run("running cluster", func(t *testing.T) {
			p := newDynamic()
			p.Config.Spec.Hosts[0].Metadata.K0sRunningVersion = version.MustParse("v1.33.1+k0s.0")
			require.NoError(t, p.validateWorkerProfiles())
		})

		t.Run("restored cluster", func(t *testing.T) {
			p := newDynamic()
			p.RestoreFrom = "backup.tar.gz"
			require.NoError(t, p.validateWorkerProfiles())
		})
	})

	// InitializeK0s only sets spec.k0s.dynamicConfig from the install flags of a new leader later
	t.Run("dynamic config from the install flags", func(t *testing.T) {
		newFlagged := func() *ValidateFacts {
			p := newPhase(profiles("custom"), worker("other"))
			p.Config.Spec.Hosts[0].InstallFlags = cluster.Flags{"--enable-dynamic-config"}
			return p
		}

		t.Run("new cluster", func(t *testing.T) {
			require.ErrorContains(t, newFlagged().validateWorkerProfiles(), notDefined)
		})

		t.Run("restored cluster", func(t *testing.T) {
			p := newFlagged()
			p.RestoreFrom = "backup.tar.gz"
			require.NoError(t, p.validateWorkerProfiles())
		})

		t.Run("disabled", func(t *testing.T) {
			p := newFlagged()
			p.Config.Spec.Hosts[0].InstallFlags = cluster.Flags{"--enable-dynamic-config=false"}
			p.RestoreFrom = "backup.tar.gz"
			require.ErrorContains(t, p.validateWorkerProfiles(), notDefined)
		})
	})

	// ConfigureK0s merges the k0s.config of a controller over spec.k0s.config
	t.Run("controller configuration", func(t *testing.T) {
		withOverrides := func(base dig.Mapping, overrides ...dig.Mapping) *ValidateFacts {
			p := newPhase(base, worker("other"))
			p.Config.Spec.Hosts = p.Config.Spec.Hosts[1:]
			for _, o := range overrides {
				c := &cluster.Host{Role: "controller"}
				if o != nil {
					c.K0s = &cluster.HostK0s{Config: o}
				}
				p.Config.Spec.Hosts = append(cluster.Hosts{c}, p.Config.Spec.Hosts...)
			}
			return p
		}
		const notOnController = `worker profile "other" is not defined in the k0s config of`

		t.Run("defined in every override", func(t *testing.T) {
			require.NoError(t, withOverrides(profiles("custom"), profiles("other"), profiles("other")).validateWorkerProfiles())
		})

		t.Run("removed by an override", func(t *testing.T) {
			require.ErrorContains(t, withOverrides(profiles("other"), profiles("custom")).validateWorkerProfiles(), notOnController)
		})

		t.Run("cleared by a null", func(t *testing.T) {
			cleared := dig.Mapping{"spec": dig.Mapping{"workerProfiles": nil}}
			require.ErrorContains(t, withOverrides(profiles("other"), cleared).validateWorkerProfiles(), notOnController)
		})

		t.Run("differs between controllers", func(t *testing.T) {
			require.ErrorContains(t, withOverrides(profiles("custom"), profiles("other"), nil).validateWorkerProfiles(), notOnController)
		})
	})

	t.Run("restored cluster without dynamic config", func(t *testing.T) {
		p := newPhase(profiles("custom"), worker("other"))
		p.RestoreFrom = "backup.tar.gz"
		require.ErrorContains(t, p.validateWorkerProfiles(), notDefined)
	})
}

func TestValidateWorkerProfileChanges(t *testing.T) {
	newPhase := func(k0sVersion string, running cluster.Flags, profile string) (*ValidateFacts, *cluster.Host) {
		h := &cluster.Host{Role: "worker", Profile: profile}
		h.Metadata.K0sRunningVersion = version.MustParse("v1.27.1+k0s.0")
		h.Metadata.K0sStatusArgs = running
		p := &ValidateFacts{GenericPhase: GenericPhase{Config: &v1beta1.Cluster{Spec: &cluster.Spec{
			Hosts: cluster.Hosts{h},
			K0s:   &cluster.K0s{Version: version.MustParse(k0sVersion)},
		}}}}
		return p, h
	}
	const old = "v1.27.1+k0s.0"
	const notSupported = "is not supported in k0s version v1.27.1+k0s.0"

	t.Run("changed on an old version", func(t *testing.T) {
		p, _ := newPhase(old, cluster.Flags{"--profile=custom"}, "other")
		require.ErrorContains(t, p.validateWorkerProfileChanges(), notSupported)
	})

	t.Run("set on an old version", func(t *testing.T) {
		p, _ := newPhase(old, nil, "custom")
		require.ErrorContains(t, p.validateWorkerProfileChanges(), notSupported)
	})

	t.Run("removed on an old version", func(t *testing.T) {
		p, _ := newPhase(old, cluster.Flags{"--profile=custom"}, "")
		require.ErrorContains(t, p.validateWorkerProfileChanges(), notSupported)
	})

	t.Run("unchanged on an old version", func(t *testing.T) {
		p, _ := newPhase(old, cluster.Flags{"--profile=custom"}, "custom")
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("changed on a supported version", func(t *testing.T) {
		p, _ := newPhase(cluster.K0sForceFlagSince.String(), cluster.Flags{"--profile=custom"}, "other")
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("existing binary on an old version", func(t *testing.T) {
		p, h := newPhase(cluster.K0sForceFlagSince.String(), cluster.Flags{"--profile=custom"}, "other")
		h.UseExistingK0s = true
		h.Metadata.K0sBinaryVersion = version.MustParse(old)
		require.ErrorContains(t, p.validateWorkerProfileChanges(), notSupported)
	})

	t.Run("existing binary on a supported version", func(t *testing.T) {
		p, h := newPhase(cluster.K0sForceFlagSince.String(), cluster.Flags{"--profile=custom"}, "other")
		h.UseExistingK0s = true
		h.Metadata.K0sBinaryVersion = cluster.K0sForceFlagSince
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("old binary that gets replaced", func(t *testing.T) {
		p, h := newPhase(cluster.K0sForceFlagSince.String(), cluster.Flags{"--profile=custom"}, "other")
		h.Metadata.K0sBinaryVersion = version.MustParse(old)
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("not installed", func(t *testing.T) {
		p, h := newPhase(old, nil, "custom")
		h.Metadata.K0sRunningVersion = nil
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("reset host", func(t *testing.T) {
		p, h := newPhase(old, cluster.Flags{"--profile=custom"}, "other")
		h.Reset = true
		require.NoError(t, p.validateWorkerProfileChanges())
	})

	t.Run("set in installFlags", func(t *testing.T) {
		p, h := newPhase(old, cluster.Flags{"--profile=custom"}, "")
		h.InstallFlags = cluster.Flags{"--profile=other"}
		require.NoError(t, p.validateWorkerProfileChanges())
	})
}
