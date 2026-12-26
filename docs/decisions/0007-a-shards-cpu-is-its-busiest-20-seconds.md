# 0007. A shard's CPU is that of its busiest 20 seconds, not of its busiest moment

- Date: 2026-12-26
- Status: accepted
- Applies to: localci (core)

## Context
An automatic shard count comes from what the last run's largest shard used. For CPU that was the highest single sample.
When a test command starts, its runtime and its browser take every core they find for a second or two: about 2 CPUs, in
shards that then used less than half of one. With four CPUs a suite went from 4 shards to 2 and then to 1, and stayed
there: 48 short tests took 65 s instead of 19 s, on an idle machine. A shard on its own starts faster and so peaks
higher, so the count never came back.

## Decision
The CPU of a process tree is its mean over the 20 seconds in which it was busiest; a tree that ends sooner counts as its
whole life. The test commands a shard runs one after another are measured as one piece of work. Memory is still the
highest sample.

## Options considered
- The mean of the whole life: a suite that works hard for a minute and then waits would be taken for a light one.
- A cap on the learned CPU: the right number depends on the suite.
- The same for memory: memory that does not fit kills something. CPU that does not fit is shared, and things take longer.

## Consequences
Runs plan more shards where the peak was only the start. Shards that start together compete for a few seconds. A shard
with its own stack still counts as at least one CPU, so there are never more of those than CPUs. What was stored before
is still a peak: the first run after an update plans with it, and the next one with the new measure.

## Enforcement
- `TestBusyIsTheBusiestSpanNotTheBusiestMoment` and `TestCommandsThatShareABusyAddUp`.
- `TestEveryCommandOfAShardAddsToOneCPUMeasure`.
