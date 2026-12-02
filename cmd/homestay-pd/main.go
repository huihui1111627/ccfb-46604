// Command homestay-pd runs the hierarchical prefix-delegation simulation.
//
//	homestay-pd selftest [--seed N] [--duration T] [--houses N]
//	    Headless fixed-seed run with invariant checkpoints and report tables.
//	homestay-pd serve [--addr :8080] [--seed N]
//	    Builds the scenario and serves the dashboard at http://localhost:8080.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"homestay-pd/core"
	"homestay-pd/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "selftest":
		runSelfTest(os.Args[2:])
	case "serve":
		runServe(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `民宿集群层级前缀自动分配模拟

用法:
  homestay-pd selftest [--seed N] [--duration T] [--houses N] [--loss P]
  homestay-pd serve    [--addr :8080] [--seed N] [--duration T]
`)
}

func runSelfTest(args []string) {
	fs := flag.NewFlagSet("selftest", flag.ExitOnError)
	seed := fs.Int64("seed", 20261203, "固定随机种子")
	duration := fs.Int64("duration", 6000, "模拟时长(tick)")
	houses := fs.Int("houses", 12, "初始民宿数量")
	maxHouses := fs.Int("max-houses", 42, "民宿数量上限")
	loss := fs.Int("loss", 8, "链路丢包率百分比")
	_ = fs.Parse(args)

	cfg := core.DefaultScenarioConfig()
	cfg.Seed = *seed
	cfg.Duration = *duration
	cfg.InitialHouses = *houses
	cfg.MaxHouses = *maxHouses
	cfg.LossPct = *loss

	sim, err := core.BuildScenario(cfg)
	if err != nil {
		log.Fatalf("场景构建失败: %v", err)
	}
	fmt.Printf("种子=%d 初始民宿=%d 上限=%d 丢包=%d%% 时长=%d tick\n\n",
		cfg.Seed, cfg.InitialHouses, cfg.MaxHouses, cfg.LossPct, cfg.Duration)
	sim.Run(cfg.Duration)

	report := core.BuildReport(sim, cfg)
	fmt.Print(report)
	if sim.StatsSnapshot().InvariantFails > 0 {
		os.Exit(1)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "HTTP 监听地址")
	seed := fs.Int64("seed", 20261203, "固定随机种子")
	duration := fs.Int64("duration", 12000, "模拟时长(tick)")
	_ = fs.Parse(args)

	cfg := core.DefaultScenarioConfig()
	cfg.Seed = *seed
	cfg.Duration = *duration
	sim, err := core.BuildScenario(cfg)
	if err != nil {
		log.Fatalf("场景构建失败: %v", err)
	}
	srv := web.NewServer(sim, cfg.Duration)
	go srv.AutoRunner(300 * time.Millisecond) // 0.3s wall-clock per 10-tick batch
	fmt.Printf("仪表盘已启动: http://localhost%s/\n", *addr)
	log.Fatal(http.ListenAndServe(*addr, srv.Handler()))
}
