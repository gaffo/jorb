# How AIMDRateLimiter finds an API's limit

These charts show the rate of an [`AIMDRateLimiter`](../../ratelimit.go) with
its default settings, against an API whose limit it doesn't know. The time is
what you would really see.

While calls succeed, the rate goes up by 2% every second, and by at least 0.5
calls per second. When a call is rejected, it goes down by 15%. So once the
limiter has found the limit it goes up and down between about 90% and 107% of
it, and has a call rejected about every 8 seconds. With a limit below 25 calls
per second it is more often, because 0.5 is more than 2% there. At 10 it is
about every 2 seconds, and the rate stays between 85% and 100% of the limit.

The API here is a simple one: it accepts calls up to its limit, with short
bursts, and rejects the rest. The calls go out one after another and take no
time. With real APIs more calls are rejected and the rate moves less evenly,
because many calls run at once and results take time to come back. Some APIs
also count calls per minute or hour.

## Starting low

The limit is 10,000 calls per second, and the limiter starts at 50. It gets
there in about 4.5 minutes:

![The rate climbs from 50 to 10,000 in about 4.5 minutes and then stays close to it](charts/scenario_high_quota_10k.png)

The limit is 100, and the limiter starts at 20:

![The rate climbs from 20 to 100 in about 80 seconds and then stays close to it](charts/scenario_scaled_high_100.png)

Above 25 calls per second it climbs by a percentage, so a limit twice as high
takes only 35 seconds longer to reach.

## Starting too high

The limit is 10 calls per second, and the limiter starts at 8,000. The y axis
is logarithmic, so that both fit:

![The rate falls from 8,000 to 10 in about 25 seconds and then stays close to it](charts/scenario_low_quota_10.png)

It gets down in about 25 seconds, because it slows down at most twice per
second. If the workers can keep up with such a rate, more than 25,000 calls
are rejected in that time. Some APIs block clients for much less, so start low
if you don't know the limit.

Starting at 200 takes about 12 seconds:

![The rate falls from 200 to 10 in about 12 seconds and then stays close to it](charts/scenario_scaled_low_10.png)

## Choosing settings

- **Initial:** a rate the API surely allows. 10 is fine if you don't know,
  unless the limit may be even lower.
- **Max:** the highest rate you want, whatever the API allows.
- **IncreaseFactor:** keep 1.02 for an API you don't know. 1.05 finds a new
  limit in less than half the time, but more calls are rejected. Only use it if
  the API doesn't block clients that hit its limit often. If it does, and you
  have hundreds of calls open at once, use 1.005. It takes about 11 minutes from
  10 to 1,000 instead of 4, but with 2% each step is so many calls that they can
  get you blocked.
- **BackoffFactor:** lower values keep further away from the limit. With 0.5,
  the limiter uses only about three quarters of a limit per second. But with a
  quota per minute it is only a little slower than 0.85, and often has only half
  as many calls rejected.

## Drawing the charts again

```sh
cd examples/aimd/gencharts && go run .
```

[`gencharts`](gencharts/) is a Go module of its own, so that jorb doesn't
depend on [Gonum Plot](https://gonum.org/v1/plot/). The same simulation runs
as a test in [`aimd_scenario_test.go`](../../aimd_scenario_test.go).
