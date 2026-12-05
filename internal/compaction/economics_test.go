package compaction

import "testing"

func TestCompactionPays(t *testing.T) {
	// 10:1 input/cache-read with default 1.25x write multiplier:
	// dropping 4000 tokens out of a 12000-token tail with 20 remaining turns:
	//   benefit = 4000 * 20 * 0.3e-6 = 0.024
	//   cost    = (12000 - 4000) * (3.75 - 0.3) * 1e-6 = 0.0276 -> declines!
	// dropping 6000 tokens out of 12000:
	//   benefit = 6000 * 20 * 0.3e-6 = 0.036
	//   cost    = 6000 * 3.45e-6 = 0.0207 -> pays!
	cfg10x := CacheEconomics{
		PriceInput:     3.0,
		PriceCacheRead: 0.3,
		ExpectedTurns:  30,
	}
	if pays, benefit, cost := CompactionPays(4000, 12000, 10, cfg10x); pays {
		t.Errorf("4000/12000 @10x should not pay: benefit=%f cost=%f", benefit, cost)
	}
	if pays, benefit, cost := CompactionPays(6000, 12000, 10, cfg10x); !pays {
		t.Errorf("6000/12000 @10x should pay: benefit=%f cost=%f", benefit, cost)
	}

	// 50:1 cheap-model cache ratio (input 1.0, cache_read 0.02, write 1.25):
	// almost never pays back.
	cfg50x := CacheEconomics{
		PriceInput:     1.0,
		PriceCacheRead: 0.02,
		ExpectedTurns:  30,
	}
	if pays, _, _ := CompactionPays(6000, 12000, 10, cfg50x); pays {
		t.Error("6000/12000 @50x should not pay back over 20 remaining turns")
	}

	// 1.0x cache write (DeepSeek / local): cheaper break-even than 1.25x or 2.0x.
	cfg1x := cfg10x
	cfg1x.PriceCacheWrite = 3.0
	if pays, benefit, cost := CompactionPays(4500, 12000, 10, cfg1x); !pays {
		t.Errorf("4500/12000 @1.0x write should pay: benefit=%f cost=%f", benefit, cost)
	}
	// At 5000/12000: 1.25x pays (0.030 > 0.02415), 2.0x declines (0.030 < 0.0399).
	if pays, benefit, cost := CompactionPays(5000, 12000, 10, cfg10x); !pays {
		t.Errorf("5000/12000 @1.25x write should pay: benefit=%f cost=%f", benefit, cost)
	}
	cfg2x := cfg10x
	cfg2x.PriceCacheWrite = 6.0
	if pays, benefit, cost := CompactionPays(5000, 12000, 10, cfg2x); pays {
		t.Errorf("5000/12000 @2.0x write should decline: benefit=%f cost=%f", benefit, cost)
	}

	// Edge cases: non-positive savings never pay; saving >= tail pays when readPrice > 0.
	if pays, _, _ := CompactionPays(0, 10000, 5, cfg10x); pays {
		t.Error("zero savings must never pay")
	}
	if pays, _, _ := CompactionPays(5000, 4000, 25, cfg10x); !pays {
		t.Error("saving >= tail with zero re-cached cost must pay")
	}
	if rem := cfg10x.RemainingTurns(50); rem != DefaultMinRemainingTurns {
		t.Errorf("RemainingTurns(50) = %d, want floor %d", rem, DefaultMinRemainingTurns)
	}
}
