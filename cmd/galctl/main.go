// Command galctl is the CLI front-end to the gcachelens core. It exercises
// the same internal packages the Wails GUI binds, so the prediction / sizing
// logic can be validated against a real cluster without the desktop app.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"gcachelens/internal/galera"
	"gcachelens/internal/profile"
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
	case "grastate":
		err = cmdGrastate(args)
	case "kill":
		err = cmdKill(args)
	case "gap":
		err = cmdGap(args)
	case "recover":
		err = cmdRecover(args)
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

Destructive test (profile must be TestOnly):
  galctl grastate   --profile <name> --node <node>
  galctl kill       --profile <name> --victim <node> [--donor <node>] --yes
  galctl gap        --profile <name> --donor <node> --victim-seqno <N> [--watch]
  galctl recover    --profile <name> --victim <node> --yes

Profiles live in ~/.gcachelens/profiles.json (shareable with the GUI).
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

func cmdKill(args []string) error {
	fs := flag.NewFlagSet("kill", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	victim := fs.String("victim", "", "victim node")
	donor := fs.String("donor", "", "donor node (default auto)")
	yes := fs.Bool("yes", false, "confirm destructive stop")
	_ = fs.Parse(args)
	if *victim == "" {
		return fmt.Errorf("--victim is required")
	}
	if !*yes {
		return fmt.Errorf("destructive: stops mariadb on %s. re-run with --yes", *victim)
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	r, err := c.KillNode(ctx, *victim, *donor)
	if err != nil {
		return err
	}
	fmt.Printf("정지됨: victim=%s donor=%s frozen-seqno=%d\n", r.Victim, r.Donor, r.VictimSeqno)
	fmt.Printf("이제 작업을 진행한 뒤 드리프트를 보려면:\n  galctl gap --profile %s --donor %s --victim-seqno %d --watch\n",
		*name, r.Donor, r.VictimSeqno)
	return nil
}

func cmdGap(args []string) error {
	fs := flag.NewFlagSet("gap", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	donor := fs.String("donor", "", "donor node")
	victimSeqno := fs.Int64("victim-seqno", -1, "frozen victim seqno (from `kill`)")
	watch := fs.Bool("watch", false, "poll every 3s")
	_ = fs.Parse(args)
	if *donor == "" || *victimSeqno < 0 {
		return fmt.Errorf("--donor and --victim-seqno are required")
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()

	print1 := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		g, err := c.LiveGap(ctx, *donor, *victimSeqno)
		if err != nil {
			return err
		}
		method := "IST"
		if g.WouldSST {
			method = "SST"
		}
		fmt.Printf("[%s] gap=%d seqno (≈%s 쌓임)  남은여유=%d seqno (≈%s)  재기동시=%s\n",
			method, g.GapSeqno, humanBytes(int64(float64(g.GapSeqno)*g.BytesPerSeqno)),
			g.HeadroomSeqno, humanBytes(g.HeadroomBytes), method)
		return nil
	}
	if !*watch {
		return print1()
	}
	for {
		if err := print1(); err != nil {
			return err
		}
		time.Sleep(3 * time.Second)
	}
}

func cmdRecover(args []string) error {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	name := fs.String("profile", "", "profile name")
	victim := fs.String("victim", "", "victim node")
	yes := fs.Bool("yes", false, "confirm start")
	_ = fs.Parse(args)
	if *victim == "" {
		return fmt.Errorf("--victim is required")
	}
	if !*yes {
		return fmt.Errorf("starts mariadb on %s (rejoin). re-run with --yes", *victim)
	}
	p, err := mustProfile(*name)
	if err != nil {
		return err
	}
	c := galera.NewClient(p)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := c.StartVictim(ctx, *victim); err != nil {
		return err
	}
	fmt.Printf("%s 기동 요청 완료 — 재조인 중. `galctl status` 로 Synced 확인하세요.\n", *victim)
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
