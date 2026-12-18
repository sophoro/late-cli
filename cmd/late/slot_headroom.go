package main

import "fmt"

// slotHeadroomNotice is the startup notice for a slot configuration that lets
// children fill the whole inference server.
//
// It exists because nothing else in the repo relates the concurrency setting to
// the server's capacity: max_async_subagents is a local number, while the slot
// count lives on the server (llama.cpp's --parallel) and is not published by
// /props, so the operator has to state it as inference-slots. When that number
// is 0/absent the answer is unknown and this returns "" — silence is the
// default behavior, unchanged for every existing config.
//
// The condition is maxAsync >= inferenceSlots, not >: with 2 slots and 2
// allowed children, a full batch already occupies every slot, and the
// orchestrator's follow-up request has to share one. It is a pure function of
// two ints (no config, no stderr) so the arithmetic is testable without running
// main; the caller decides where the text goes.
func slotHeadroomNotice(inferenceSlots, maxAsync int) string {
	if inferenceSlots <= 0 || maxAsync < inferenceSlots {
		return ""
	}
	return fmt.Sprintf(
		"inference-slots is %d and max-async-subagents allows %d at once, so a full batch of children can occupy every slot. Children and the orchestrator share this server's KV-cache pool, and every extra concurrent long-lived context raises the chance that the orchestrator's cached prompt prefix is evicted, making its next request a full re-prefill. Leave at least one slot free: keep max-async-subagents <= inference-slots-1 = %d here. Run /cache to check the measured reuse per request.",
		inferenceSlots, maxAsync, inferenceSlots-1)
}
