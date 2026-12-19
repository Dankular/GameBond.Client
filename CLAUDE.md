# GameBond.Client notes for Claude

- Bonded throughput investigation (why two lines were slower than one, the emulation rig, measured results, open
  items): `docs/bond-throughput-investigation.md`. Read it before re-investigating throughput, reordering or the fast lane.
- Hard constraint: first-packet-wins with full duplication stays. Do not propose striping.
- Distinguish measured, source-read and unverified claims (the owner asks for this).
- Quick rig run (~1 min, 5 s per case, strict duplication on): `netstack/quick.sh <go.work with netstack, native-edge, local Core>`.
