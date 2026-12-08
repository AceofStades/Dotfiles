package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
)

const installedECMPHelper = "/usr/local/libexec/neko-ecmp-route"

func ecmpHelperPath() string {
	if envPath := os.Getenv("NEKO_ECMP_HELPER"); envPath != "" {
		if fi, err := os.Stat(envPath); err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
			return envPath
		}
	}
	fi, err := os.Stat(installedECMPHelper)
	if err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
		return installedECMPHelper
	}
	return ""
}

func hasKernelECMPRule(v6 bool) bool {
	fam := "-4"
	if v6 {
		fam = "-6"
	}
	out, err := exec.Command("ip", "-j", fam, "rule", "show").Output()
	if err != nil {
		return false
	}
	var rules []ipRuleEntry
	if json.Unmarshal(out, &rules) != nil {
		return false
	}
	for _, r := range rules {
		if r.Priority == 20000 && r.Table == "250" {
			return true
		}
	}
	return false
}

// selectECMPNexthops returns the healthy, policy-routed IPv4 and IPv6 nexthop
// specifications (`gateway@iface`) for kernel L3 ECMP table 250. Each family
// only enables ECMP when 2+ active uplinks have a healthy gateway for that family.
func selectECMPNexthops(uplinks []*Uplink, enabled bool) (v4 []string, v6 []string) {
	if !enabled {
		return nil, nil
	}
	for _, u := range uplinks {
		if u == nil || !u.Active || !u.PolicyRouted || u.BudgetExceeded {
			continue
		}
		if u.V4Healthy && u.IPv4 != "" && u.IPv4Gateway != "" && u.Interface != "" {
			v4 = append(v4, u.IPv4Gateway+"@"+u.Interface)
		}
		if u.V6Healthy && u.IPv6 != "" && u.IPv6Gateway != "" && u.Interface != "" {
			v6 = append(v6, u.IPv6Gateway+"@"+u.Interface)
		}
	}
	if len(v4) < 2 {
		v4 = nil
	}
	if len(v6) < 2 {
		v6 = nil
	}
	return v4, v6
}

func (m *UplinkManager) SyncECMP(uplinks []*Uplink) {
	cfg := m.store.Get()
	v4, v6 := selectECMPNexthops(uplinks, cfg.Enabled)
	if len(v4) < 2 && len(v6) < 2 {
		m.ClearECMP()
		return
	}

	helper := ecmpHelperPath()
	if helper == "" {
		m.ecmpMu.Lock()
		warned := m.ecmpWarned
		m.ecmpWarned = true
		m.ecmpMu.Unlock()
		if !warned {
			log.Printf("[ecmp] helper %s not installed (run neko-aggregate-install-ecmp once for kernel ECMP multipath)", installedECMPHelper)
		}
		return
	}

	sig := strings.Join(v4, ",") + "|" + strings.Join(v6, ",")
	need4 := (len(v4) >= 2) != hasKernelECMPRule(false)
	need6 := (len(v6) >= 2) != hasKernelECMPRule(true)

	m.ecmpMu.Lock()
	if m.lastECMPSig == sig && !need4 && !need6 {
		m.ecmpMu.Unlock()
		return
	}
	m.ecmpMu.Unlock()

	args := []string{"apply"}
	for _, nh := range v4 {
		args = append(args, "--v4", nh)
	}
	for _, nh := range v6 {
		args = append(args, "--v6", nh)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, helper, args...).CombinedOutput(); err != nil {
		m.ecmpMu.Lock()
		warned := m.ecmpWarned
		m.ecmpWarned = true
		m.ecmpMu.Unlock()
		if !warned {
			log.Printf("[ecmp] apply failed (%v): %s", err, strings.TrimSpace(string(out)))
		}
		return
	}

	m.ecmpMu.Lock()
	m.lastECMPSig = sig
	m.ecmpWarned = false
	m.ecmpMu.Unlock()
	log.Printf("[ecmp] installed kernel ECMP multipath (table 250, v4=%d nexthops, v6=%d nexthops)", len(v4), len(v6))
}

func (m *UplinkManager) ClearECMP() {
	m.ecmpMu.Lock()
	hadSig := m.lastECMPSig != ""
	m.ecmpMu.Unlock()

	if !hadSig && !hasKernelECMPRule(false) && !hasKernelECMPRule(true) {
		return
	}
	helper := ecmpHelperPath()
	if helper == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, helper, "clear").CombinedOutput(); err != nil {
		log.Printf("[ecmp] clear failed (%v): %s", err, strings.TrimSpace(string(out)))
		return
	}
	m.ecmpMu.Lock()
	m.lastECMPSig = ""
	m.ecmpMu.Unlock()
	log.Printf("[ecmp] cleared kernel ECMP multipath (table 250)")
}
