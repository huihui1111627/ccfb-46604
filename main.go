package main

import "flag"

func main() {
	mode := flag.String("mode", "web", "运行模式: web | selftest")
	seed := flag.Int64("seed", 7, "随机种子（自测可复现）")
	ticks := flag.Int("ticks", 420, "自测运行的时刻数")
	addr := flag.String("addr", ":8080", "网页监听地址")
	flag.Parse()

	if *mode == "selftest" {
		selftest(*seed, *ticks)
		return
	}
	e := buildScenario(*seed)
	serveWeb(e, *addr)
}
