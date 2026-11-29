// Package turncredits owns pricing and transactional settlement for the fixed local Demo.
package turncredits

import "errors"

var errUnpriced = errors.New("unpriced credit meter")

const TariffVersion = "cny-2026-11-29"
const previousTariffVersion = "cny-2026-11-28"
const commandMeter = "policy.native.unknown"

// Prices are integer nano-CNY per token, image or successful tool invocation.
// Sources: platform.minimax.cn/docs/pricing/overview, platform.kimi.com/docs/pricing/{chat,websearch},
// docs.volcengine.com/docs/ark/model-pricing. An unlisted meter stays pending.
var tariff = func() map[string]int64 {
	rates := map[string]int64{
		"minimax.hosted_search": 30_000_000, "kimi.hosted_search": 30_000_000,
		"kimi.web.basic": 10_000_000, "kimi.web.pro": 15_000_000, "kimi.web.fetch": 10_000_000,
		"ark.seedream5.output.small": 300_000_000, "ark.seedream5.output.large": 600_000_000,
		"ark.seedream5.extra_input":   20_000_000,
		"ark.seedance25.480_720.text": 70_000, "ark.seedance25.480_720.video": 42_000,
		"ark.seedance25.1080.text": 77_000, "ark.seedance25.1080.video": 46_000,
		"ark.seedance25.4k.text": 31_000, "ark.seedance25.4k.video": 19_000,
	}
	for prefix, values := range map[string][3]int64{
		"minimax.m3.standard.small": {2100, 420, 8400}, "minimax.m3.standard.large": {4200, 840, 16800},
		"minimax.m3.priority.small": {3150, 630, 12600}, "minimax.m3.priority.large": {6300, 1260, 25200},
		"minimax.flash.standard": {1000, 100, 4000}, "kimi.k31": {13000, 1300, 68000}, "kimi.k3": {20000, 2000, 100000},
	} {
		rates[prefix+".input"], rates[prefix+".cached"], rates[prefix+".output"] = values[0], values[1], values[2]
		if prefix == "kimi.k31" || prefix == "kimi.k3" {
			rates[prefix+".write_5m"] = values[0]
			rates[prefix+".write_1h"] = 2 * values[0]
		}
	}
	return rates
}()

// Retain prior published versions. An operation pins its version at dispatch.
var tariffVersions = func() map[string]map[string]int64 {
	previous := make(map[string]int64, len(tariff))
	for k, v := range tariff {
		previous[k] = v
	}
	// A fixed fee in points, priced separately from official CNY quantities.
	tariff[commandMeter] = 0
	return map[string]map[string]int64{previousTariffVersion: previous, TariffVersion: tariff}
}()

func unitPrice(version, meter string) (int64, error) {
	if meter == commandMeter && tariffVersions[version] != nil {
		return 0, nil
	}
	rate, ok := tariffVersions[version][meter]
	if !ok {
		return 0, errUnpriced
	}
	return rate, nil
}
