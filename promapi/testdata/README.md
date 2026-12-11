`instant.json` records HTTP status and raw JSON from Prometheus 3.14.0
(`d7598b7141418fa35be2b5ec5d0fefb634199610`). The reference server used a
one-minute evaluation interval and samples loaded with `promtool tsdb create-blocks-from openmetrics`.

```text
# TYPE demo_temperature_celsius gauge
demo_temperature_celsius{room="east"} 10 1000.010
demo_temperature_celsius{room="east"} 12.5 1000.100
demo_temperature_celsius{room="west"} 8 1000.100
# EOF
```

The Go tests expose those samples through a loopback select endpoint and
compare the complete JSON bodies. Tenant authorization is tested separately
because it is configured by CarbonAPI.
