package shard

// LevelTenant is the isolation level where every shard runs against one shared stack and one shared database,
// each in a tenant its own flow made (see the roadmap's Contracts).
const LevelTenant = "tenant"

// StackShare is the share of a shard's memory that belongs to the stack rather than to the test process, used
// until the two are measured apart: with tenant isolation the stack is paid once for the whole run (see
// Ask.Tenant).
const StackShare = 0.5
