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

Two more things moved the count with nothing changed. The CPU of the largest shard stood for all of them, so one shard
at 1.01 took four CPUs from 4 shards to 3. And the last run counted whatever it was: after a run of one test, which is
all start, the whole suite went from 4 shards to 2, and from 19 s to 34 s. `localci watch` makes such runs all day.

## Decision
The CPU of a process tree is its mean over the 20 seconds in which it was busiest; a tree that ends sooner counts as its
whole life. The test commands a shard runs one after another are measured as one piece of work. Memory is still the
highest sample.

A suite learns from its last whole run that passed: the mean CPU of its shards and the memory of the largest. A whole
run that failed speaks only when none of the last 20 passed. A run of some tests, or a cancelled one, speaks only when
there is no whole run, and then only for the memory.

## Options considered
- The mean of the whole life: a suite that works hard for a minute and then waits would be taken for a light one.
- A cap on the learned CPU: the right number depends on the suite.
- The same for memory: memory that does not fit kills something. CPU that does not fit is shared, and things take longer.

- The median of several runs: slower to follow a suite that changed, and a day of short runs still outvotes the rest.

## Consequences
Runs plan more shards where the peak was only the start. Shards that start together compete for a few seconds. A shard
with its own stack still counts as at least one CPU, so there are never more of those than CPUs. What was stored before
is still a peak: the first run after an update plans with it, and the next one with the new measure.

## Enforcement
- `TestBusyIsTheBusiestSpanNotTheBusiestMoment` and `TestCommandsThatShareABusyAddUp`.
- `TestTheCountLearnsFromWholeRunsThatPassed`.
- `TestEveryCommandOfAShardAddsToOneCPUMeasure`.
