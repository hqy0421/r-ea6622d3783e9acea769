# Temporary Quotas (time-bounded capacity increments)

Emergency releases often need a short-term capacity increase on top of the
permanent quota. Editing `spec.hard` directly works, but the raised value is
easy to forget about, so the extra headroom becomes permanent. Temporary
quotas make the increment declarative and self-expiring while keeping every
enforcement decision derived from the current time.

## API

`spec.temporaryQuotas` is a list of additive increments. Each entry names one
resource and one half-open time window `[startTime, expireTime)`:

```yaml
spec:
  hard:
    pods: "5"
  temporaryQuotas:
    - resource: pods
      amount: "5"
      startTime: "2026-11-27T18:00:00Z"
      expireTime: "2026-11-28T02:00:00Z"
```

Field rules (enforced both by CRD CEL and the validating webhook):

- `resource` must already exist in `spec.hard` — a temporary quota can only
  extend a tracked resource, never introduce one.
- `amount` must be strictly positive; multiple active entries for the same
  resource are summed with each other and with `hard`.
- `expireTime` must be strictly after `startTime`.
- An entry is active while `startTime <= now < expireTime`. At exactly
  `expireTime` it has lapsed.

## How enforcement works

The enforced (effective) limit for every resource is recomputed from
`spec.hard` plus the currently active temporary entries:

- **Admission** resolves the active set from the clock on every request, so
  the raised limit applies inside the window and the base limit applies after
  it, with no cleanup step.
- **Reconciliation** writes the effective limit to
  `status.total.hard` and the temporary portion to
  `status.total.temporary`. Both revert automatically at expiry.
- The controller requeues itself for the next window boundary (the earliest
  future `startTime`/`expireTime`), so activation and expiry are timely even
  when nothing else changes in the cluster.

### Expiry never deletes anything

Temporary entries are never removed from `spec`, and observed usage is never
re-based on expiry. If pods (or any tracked resource) created during the burst
remain after the window closes:

- they keep being counted in `status.total.used`;
- new requests are denied once usage would exceed the restored base limit
  (or admitted with a recorded violation when `enforcementMode: ReportOnly`);
- `QuotaExceeded` events and the `QuotaBreached` alert fire against the base
  limit as usual.

This is deliberate: capacity that is no longer paid for must not silently
keep being consumed.

## Extending and revoking

Because every reconcile and admission derives the effective limit from the
current `spec`, an in-flight expiry reconcile can never overwrite an updated
configuration:

- **Extend**: push `expireTime` further into the future. The next reconcile
  recomputes the requeue time; at the old expiry instant the entry is still
  active because its window was extended.
- **Revoke**: set `expireTime` to a past time (or delete the entry). The next
  reconcile/admission immediately restores the base limit; no restart is
  required and no stale wake can re-apply the increment.

A controller restart yields the same result at the same wall-clock instant:
the resolution is a pure function of `spec` and the current time and holds no
in-memory state.

## Metrics

| Metric | Meaning |
| --- | --- |
| `pac_quota_controller_crq_hard` | Effective enforced limit (base + active increments) — what admission actually applies. |
| `pac_quota_controller_crq_base_hard` | Permanent `spec.hard` value, unaffected by temporary entries. |
| `pac_quota_controller_crq_temporary_hard` | Amount currently contributed by active temporary entries (0/absent when none are active). |

`pac_quota_controller_crq_total_usage` (used/hard ratio) and the
`QuotaBreached` alert follow the **effective** limit, so they quiet down while
a legitimate burst is in force and resume against the base limit as soon as
the window closes. Compare `crq_hard` against `crq_base_hard` on dashboards to
see how much headroom is temporary.

## Status example

While the entry above is active, then after it lapses:

```yaml
status:
  total:
    hard:        {pods: "10"}   # active:    5 base + 5 temporary
    temporary:   {pods: "5"}
    used:        {pods: "8"}
# after expireTime:
  total:
    hard:        {pods: "5"}    # base limit restored, entry still in spec
    temporary:   {}
    used:        {pods: "8"}    # measured usage retained; new requests denied past 5
```
