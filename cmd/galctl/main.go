// Command galctl is the CLI front-end to the galera-tester core. It exercises
// the same internal packages the Wails GUI binds, so the prediction / sizing
// logic can be validated against a real cluster without the desktop app.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"galera-tester/internal/galera"
	"galera-tester/internal/profile"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "profiles":
		err = cmdProfiles(args)
	case "status":
		err = cmdStatus(args)
	case "predict":
		err = cmdPredict(args)
	case "throughput":
		err = cmdThroughput(args)
	case "opcost":
		err = cmdOpCost(args)
	case "grastate":
		err = cmdGrastate(args)
	case "bench":
		err = cmdBench(args)
	case "recommend":
		err = cmdRecommend(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `galctl — Galera IST/SST tester CLI

Usage:
  galctl profiles list
  galctl profiles import <file.json>
  galctl profiles export
  galctl status     --profile <name>
  galctl predict    --profile <name> --victim <node> [--donor <node>]
  galctl throughput --profile <name> --node <node> [--window 30s]
  galctl opcost     --profile <name> --node <node> --label <name> [--count N]

Phase 2 (destructive — profile must be TestOnly):
  galctl grastate   --profile <name> --node <node>
  galctl bench      --profile <name> --victim <node> --mode ist|sst [--donor <node>]
                    [--target-gap N] [--grow-timeout 30m] [--recover-timeout 30m] --yes
  galctl recommend  --bph <bytes/hour> --hours <h> [--margin 1.3]

Profiles live in ~/.galera-tester/profiles.json (shareable with the GUI).
`)
}

func store() (*profile.Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return profile.New(home)
}

func mustProfile(name string) (profile.Profile, error) {
	s, err := store()
	if err != nil {
		return profile.Profile{}, err
	}
	return s.GetByName(name)
}

func cmdProfiles(args []string) error {
	s, err := store()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("profiles: need a subcommand (list|import|export)")
	}
	switch args[0] {
	case "list":
		ps, err := s.List()
		if err != nil {
			return err
		}
		if len(ps) == 0 {
			fmt.Println("(no profiles; create one with `profiles import`)")
			return nil
		}
		for _, p := range ps {
			fmt.Printf("%-20s  nodes=%d  dataDir=%s  testOnly=%v\n",
				p.Name, len(p.Nodes), p.DataDir, p.TestOnly)
		}
		return nil
	case "import":
		if len(args) < 2 {
			return fmt.Errorf("profiles import <file.json>")
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		n, err := s.Import(b)
		if err != nil {
			return err
		}
		fmt.Printf("imported %d profile(s)\n", n)
		return nil
	case "export":
		b, err := s.Export()
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	default:
		return fmt.Errorf("profiles: unknown subcommand %q", args[0])
	}
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	_ = fs.Parse(args)
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	for _, n := range p.Nodes {
		if n.Role == "garb" {
			fmt.Printf("%-10s garb (arbitrator, no SQL)\n", n.Name)
			continue
		}
		st := c.ReadStatus(ctx, n.Name)
		if !st.Reachable {
			fmt.Printf("%-10s UNREACHABLE: %s\n", n.Name, st.Err)
			continue
		}
		gc := st.GCache
		sz := humanBytes(gc.SizeBytes)
		if !gc.SizeExplicit {
			sz += " (default)"
		}
		fmt.Printf("%-10s %s  state=%s ready=%v size=%d  seqno=%d cachedDownto=%d window=%d\n"+
			"           gcache.size=%s recover=%s keep_pages=%s\n",
			n.Name, st.ClusterStatus, st.LocalStateComment, st.Ready, st.ClusterSize,
			st.LastCommitted, st.CachedDownto, st.LastCommitted-st.CachedDownto,
			sz, gc.Recover, humanBytes(gc.KeepPagesSize))
	}
	return nil
}

func cmdPredict(args []string) error {
	fs := flag.NewFlagSet("predict", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	victim := fs.String("victim", "", "victim node name")
	donor := fs.String("donor", "", "donor node name (default: first other live node)")
	asJSON := fs.Bool("json", false, "emit JSON")
	_ = fs.Parse(args)
	if *victim == "" {
		return fmt.Errorf("--victim is required")
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	v, err := c.PredictKillNow(ctx, *victim, *donor)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(v)
	}
	fmt.Printf("victim=%s donor=%s (kill-now 시뮬레이션)\n", v.Victim, v.Donor)
	fmt.Printf("  판정: %s\n", v.Method)
	fmt.Printf("  근거: %s\n", v.Reason)
	fmt.Printf("  donor seqno(now)=%d  cachedDownto=%d  window=%d  안전임계=%d\n",
		v.DonorNow, v.DonorOldest, v.WindowSeqno, v.SafetyThreshold)
	fmt.Printf("  gcache 유효크기=%s (size=%s recover=%s keep_pages=%s)\n",
		humanBytes(v.GCache.EffectiveSizeBytes()), humanBytes(v.GCache.SizeBytes),
		v.GCache.Recover, humanBytes(v.GCache.KeepPagesSize))
	fmt.Printf("  헤드룸: %d seqno ≈ %s (이만큼 더 써지기 전엔 IST 유지)\n",
		v.HeadroomSeqno, humanBytes(v.HeadroomBytes))
	return nil
}

func cmdThroughput(args []string) error {
	fs := flag.NewFlagSet("throughput", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	node := fs.String("node", "", "node to sample")
	window := fs.Duration("window", 30*time.Second, "sampling window")
	_ = fs.Parse(args)
	if *node == "" {
		return fmt.Errorf("--node is required")
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), *window+20*time.Second)
	defer cancel()

	fmt.Printf("sampling %s for %s ...\n", *node, *window)
	t, err := c.MeasureThroughput(ctx, *node, *window)
	if err != nil {
		return err
	}
	fmt.Printf("  seqno/hr = %.0f   bytes/hr = %s   bytes/writeset = %.0f   (writesets=%d in %.0fs)\n",
		t.SeqnoPerHour, humanBytes(int64(t.BytesPerHour)), t.BytesPerSeqno,
		t.WritesetsDelta, t.WindowSeconds)
	return nil
}

func cmdOpCost(args []string) error {
	fs := flag.NewFlagSet("opcost", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	node := fs.String("node", "", "node to sample")
	label := fs.String("label", "operation", "operation label")
	count := fs.Int("count", 1, "how many units you will perform")
	_ = fs.Parse(args)
	if *node == "" {
		return fmt.Errorf("--node is required")
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx := context.Background()

	begin, err := c.BeginOp(ctx, *node)
	if err != nil {
		return err
	}
	fmt.Printf("기준점 캡처 완료 (seqno=%d). 이제 솔루션에서 '%s' x%d 을 수행하세요.\n",
		begin.LastCommitted, *label, *count)
	fmt.Print("완료 후 Enter 를 누르세요... ")
	bufio.NewReader(os.Stdin).ReadString('\n')

	oc, err := c.EndOp(ctx, *node, begin, *label, *count)
	if err != nil {
		return err
	}
	fmt.Printf("  '%s' x%d → Δseqno=%d  Δbytes=%s  (%.0fms)\n",
		oc.Label, oc.Count, oc.DeltaSeqno, humanBytes(oc.DeltaBytes),
		float64(oc.Elapsed.Milliseconds()))
	fmt.Printf("  단위당: %.2f seqno  %s/건\n", oc.SeqnoPerUnit, humanBytes(int64(oc.BytesPerUnit)))
	return nil
}

func cmdGrastate(args []string) error {
	fs := flag.NewFlagSet("grastate", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	node := fs.String("node", "", "node name")
	_ = fs.Parse(args)
	if *node == "" {
		return fmt.Errorf("--node is required")
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	g, err := c.ReadGrastate(ctx, *node)
	if err != nil {
		return err
	}
	fmt.Printf("uuid=%s seqno=%d safe_to_bootstrap=%d\n", g.UUID, g.Seqno, g.SafeToBootstrap)
	if g.Seqno < 0 {
		if seq, err := c.GaleraRecover(ctx, *node); err == nil && seq >= 0 {
			fmt.Printf("galera_recovery 복구 seqno=%d\n", seq)
		}
	}
	return nil
}

func cmdBench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	victim := fs.String("victim", "", "victim node")
	donor := fs.String("donor", "", "donor node (default auto)")
	mode := fs.String("mode", "", "ist | sst")
	targetGap := fs.Int64("target-gap", 0, "wait until donor advances this many seqno before rejoin")
	growTO := fs.Duration("grow-timeout", 30*time.Minute, "max wait to grow gap")
	recoverTO := fs.Duration("recover-timeout", 30*time.Minute, "max wait for Synced")
	yes := fs.Bool("yes", false, "confirm destructive run")
	_ = fs.Parse(args)
	if *victim == "" || (*mode != "ist" && *mode != "sst") {
		return fmt.Errorf("--victim and --mode ist|sst are required")
	}
	if !*yes {
		return fmt.Errorf("destructive: stops/starts mariadb on %s. re-run with --yes", *victim)
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	if !p.TestOnly {
		return fmt.Errorf("profile %q is not TestOnly", p.Name)
	}
	c := galera.NewClient(p)
	defer c.Close()

	fmt.Printf("trial: victim=%s mode=%s target-gap=%d ...\n", *victim, *mode, *targetGap)
	res, err := c.RunTrial(context.Background(), galera.TrialOptions{
		Victim: *victim, Donor: *donor, Mode: galera.RejoinMode(*mode),
		TargetGapSeqno: *targetGap, GrowTimeout: *growTO, RecoverTimeout: *recoverTO,
	})
	// Print whatever we got even on error.
	fmt.Printf("  donor=%s gcache=%s victimSeqno@kill=%d actualGap=%d\n",
		res.Donor, humanBytes(res.GCacheSizeBytes), res.VictimSeqnoAtKill, res.ActualGapSeqno)
	fmt.Printf("  결과: method=%s synced=%v 복구시간=%.1fs\n",
		res.Recovery.Method, res.Recovery.Synced, res.Recovery.Seconds)
	if res.Recovery.Evidence != "" {
		fmt.Printf("  로그근거: %s\n", res.Recovery.Evidence)
	}
	return err
}

func cmdRecommend(args []string) error {
	fs := flag.NewFlagSet("recommend", flag.ExitOnError)
	bph := fs.Float64("bph", 0, "bytes per hour (from throughput/opcost)")
	hours := fs.Float64("hours", 2, "target IST outage window (hours)")
	margin := fs.Float64("margin", 1.3, "safety margin factor")
	_ = fs.Parse(args)
	if *bph <= 0 {
		return fmt.Errorf("--bph (bytes/hour) is required")
	}
	r := galera.RecommendGCache(*bph, *hours, *margin)
	fmt.Printf("권장 gcache.size = %s  (= %s/hr × %.1fh × %.2f)\n",
		humanBytes(r.RecommendedBytes), humanBytes(int64(r.BytesPerHour)), r.TargetHours, r.MarginFactor)
	return nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f%cB", float64(n)/float64(div), "KMGTPE"[exp])
}
