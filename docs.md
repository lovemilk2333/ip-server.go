# HTTP API and lookup design

This document describes the behavior implemented by the server. `IPInfo` is the normalized lookup model; provider responses, cache entries, geo replacement rules, and HTTP JSON all flow through that model.

## HTTP endpoints

| Method and path | Behavior | Access |
| --- | --- | --- |
| `GET /ipinfo` or `GET /ipinfo/` | Look up the network peer's address. | Public |
| `GET /ipinfo/{ip}` | Look up the supplied IPv4 or IPv6 address. | Public |
| `GET /geo/{isocode}` | Return a localized country name. | Public |
| `GET /geo/{isocode}/{region}` | Return a localized region name, accepting the subdivision code or its English name. | Public |
| `GET /geo/{isocode}/{region}/{city}` | Return a localized city name within the selected region. | Public |
| `GET /{addr}` | Redirect a valid IP address to `/ipinfo/{addr}`. Other one-segment paths return JSON 404. | Public |
| `GET /test/{ip}` | Run the same lookup and rule pipeline and include cache and rule diagnostics. | Peer-IP allowlist |

Explicit addresses use `net/netip`; invalid addresses return HTTP 400. `/ipinfo` uses the socket peer by default. Forwarded addresses are considered only when the socket peer matches a CIDR in `server.proxy-allows` and the header is listed in `server.proxy-headers`. Both settings default to empty, so forwarding is disabled by default. For comma-separated `X-Forwarded-For` values, the server walks from the trusted socket peer inward and selects the first address outside the trusted ranges. Malformed forwarded values return HTTP 400. The test route checks the resolved client peer against `server.test-allows` before parsing the target or accessing cache, rules, or providers. Its default allowlist is `127.0.0.0/8`; configuring `test-allows` replaces that default. A denied peer receives HTTP 403.

Every endpoint response, including redirects, unknown paths, and unsupported methods, uses `application/json`. Successful responses have a boolean `status: true` and numeric `code: 0`. IP lookup responses omit empty strings, zero-valued coordinates, and unset optional fields, and `query` contains the requested address. Private and reserved addresses are rejected with HTTP 400 before cache access or upstream lookup. The JSON error response has `status: false`, a numeric `code` matching the HTTP status, and an `error` message, for example `GET /ipinfo/127.0.0.1` returns {"status":false,"code":400,"error":"private or reserved IP address"}. For a public address, `GET /ipinfo/1.1.1.1` may return:

```json
{
  "status": true,
  "code": 0,
  "countryCode": "AU",
  "region": "QLD",
  "city": "South Brisbane",
  "lat": -27.4766,
  "lon": 153.0166,
  "isp": "Example ISP",
  "org": "Example Organization",
  "timezone": "Australia/Brisbane",
  "as": "AS13335",
  "query": "1.1.1.1"
}
```

The `/geo` routes return the selected localized value in a `name` field. They use the same `lang` query parameter and default/fallback language settings as `/ipinfo`. The region parameter can be a subdivision code or its English name. The city parameter is matched against the English city name in the database. For example, `/geo/US?lang=zh` returns `{"status":true,"code":0,"name":"美国"}`, `/geo/AU/NSW?lang=zh` returns `{"status":true,"code":0,"name":"新南威尔士州"}`, and `/geo/AU/NSW/Sydney?lang=zh` returns `{"status":true,"code":0,"name":"悉尼"}`. Invalid country codes return HTTP 400. A country, region, or city with no matching database row returns HTTP 404.

The response properties map from `IPInfo`: `countryCode`, `region`, `city`, `lat`, `lon`, `isp`, `org`, optional `timezone`, optional `as`, and `query`. Fields such as country name, postal code, continent, and proxy flags are not part of this model. Upstream `ip` values are discarded. Errors use `status: false`, a numeric `code` equal to the HTTP status, and a safe `error` message. For example, a lookup failure returns HTTP 502 and `{"status":false,"code":502,"error":"geolocation lookup failed"}`; internal error details are logged and not exposed. Invalid input returns HTTP 400, and denied test requests return HTTP 403.

Errors and warnings—including malformed requests, denied test access, upstream lookup failures, and geo-rule evaluation failures—are written to the configured server logger.

```sh
curl http://127.0.0.1:8080/ipinfo/1.1.1.1
```

### Exercise rules and cache

`GET /test/{ip}` uses the same lookup, cache, and geo replacement pipeline as the public routes. It adds `cache_hit`, the resolved `client_ip` used by rule expressions, `matched_rules`, and `replace_state` to the response. `replace_state.before` and `.after` contain the country, region, city, and code fields immediately before and after geo rules. Matched rule names are returned once each in configuration order. The first successful lookup for an uncached address returns `cache_hit: false`; a repeat within the cache TTL returns `true`. Authorization is checked before parsing the target or any simulated client IP. A peer outside the allowlist receives HTTP 403.

```sh
curl http://127.0.0.1:8080/test/1.1.1.1
curl 'http://127.0.0.1:8080/test/1.1.1.1?client_ip=203.0.113.7'
```

The optional `client_ip` parameter simulates the client IP seen by `src` in geo rules. It changes only rule evaluation; the test caller still must pass `server.test-allows`, and the target address in the path is still the IP sent to the upstream lookup. By default only test callers in `127.0.0.0/8` are allowed. Setting `server.test-allows` replaces that default list.

## Cache and lookup order

The cache is an in-memory, process-local, bounded LRU keyed by normalized target IP. Defaults are a 10-minute TTL and 10,000 entries; configure them with `server.cache-ttl` and `server.cache-size`. Expired entries are removed on access or while evicting. Only successful upstream `IPInfo` results are cached. The cache stores defensive copies, so per-request rules cannot mutate cached data.

For each request, the server checks the cache first. On a miss it selects an upstream provider and fetches the target. The result is cached before geo replacement rules run. The server then evaluates source-dependent rules against a request-local copy and writes the response. This means different callers can receive different rule replacements while sharing the same upstream cache entry. `/test/{ip}` includes `cache_hit: true|false`; public routes do not expose cache status.

The lookup timeout is configured with `upstream.timeout` (seconds or a duration expression). It bounds provider-limit waiting and the outgoing HTTP request. A timeout or provider error returns 502 and is not cached.

## Ordered upstream providers

`upstream.providers` accepts one provider name or an ordered sequence. For each cache miss, providers are examined from left to right. The first provider whose limiter admits the request is selected. If every provider is limited, the lookup waits until the earliest provider becomes eligible and scans the chain again, until the lookup timeout expires. A selected provider's request counts against its own limits. Provider errors do not trigger a retry against the next provider; the ordered chain is rate-limit fallback, not error failover.

Provider definitions can use the generic URL-template adapter. Each definition has a URL containing `{addr}`, optional rolling-window limits, and optional upstream-field-to-`IPInfo` mappings. The following example configures two providers in priority order:

```yaml
upstream:
  providers: [ip.sb, backup]
  timeout: 10
  http-client:
    headers:
      Accept: application/json
  definitions:
    ip.sb:
      limits:
        1m: 100
        1s: 5
      url: https://api.ip.sb/geoip/{addr}
      result-mapping:
        country_code: ISOCode
        region_code: RegionCode
        city: City
        asn: ASN
        isp: ISP
        organization: ORG
        latitude: Lat
        longitude: Lon
        timezone: Timezone
    backup:
      url: https://geo.example/{addr}
```

Each duration/count limit is independent and rolling; a provider admits a call only when all its configured limits have capacity. For example, `1m: 100` and `1s: 5` allow up to 100 requests in a rolling minute and 5 in a rolling second. Limits apply to outbound upstream calls; cache hits do not consume quota. Limiters are process-local, reset on restart, and are not shared between server instances. The generic adapter replaces `{addr}` with the path-escaped normalized target address. It reads JSON and XML according to the response `Content-Type` (including `+json` and `+xml` media types). Requests default `Origin` and `Referer` to the provider URL origin, and use a Windows 10 Chrome user-agent with a randomly selected Chrome major version (96 or later) per process start. `upstream.http-client.headers` sets outbound headers for all generic providers. `definitions.<name>.headers` adds provider-specific headers and overrides global values case-insensitively; either configuration overrides generated `Origin`, `Referer`, and `User-Agent` defaults. `Host` is applied as the outbound request host. These settings affect requests this server sends to upstream APIs such as `https://api.ip.sb`; they do not affect responses sent to clients. Malformed or unsupported content types and non-success HTTP statuses fail the lookup.

Explicit `result-mapping` entries map an upstream property name to an `IPInfo` field. Without an explicit mapping, names are matched case-insensitively after ignoring `_` and `-`, so `region` maps automatically to `Region`, `region_code` to `RegionCode`, and `country_code` to `ISOCode`. The upstream `ip` property is always ignored; the requested target remains authoritative. Numeric and string values are converted to the destination field type. Timezone values are resolved with `time.LoadLocation`, so identifiers such as `Etc/UTC` become `*time.Location`.

The generic adapter can map to these exported `IPInfo` fields (field names and Go types):

| `IPInfo` field | Go type | Meaning |
| --- | --- | --- |
| `IP` | `*netip.Addr` | Address; generic provider input is ignored and the requested address is authoritative. |
| `ISOCode` | `ISOCode` | ISO 3166-1 alpha-2 country code (for example, `CN`). |
| `Region` | `string` | Upstream subdivision name or code. Used as the display fallback when no matching region row exists. |
| `RegionCode` | `string` | State, province, or other country subdivision code (for example, `ZJ` for Zhejiang in China). This is not a country code. |
| `City` | `string` | City. |
| `ASN` | `uint32` | Autonomous system number. |
| `ISP` | `string` | Internet service provider. |
| `ORG` | `string` | Organization. |
| `Lat` | `float64` | Latitude. |
| `Lon` | `float64` | Longitude. |
| `Timezone` | `*time.Location` | IANA timezone location. |

The mapping direction is upstream key to destination field, for example `country_code: ISOCode`. For the `ip.sb` response shape shown in the README, fields such as `postal_code`, `continent_code`, `country`, `asn_organization`, and `offset` have no corresponding `IPInfo` destination and are omitted.

Providers are declared with `upstream.providers` and `upstream.definitions`; each configured provider name uses the generic URL-template adapter. Define every selected provider under `definitions`.

## Language selection and localized names

The API reads country, region, and city names from the configured SQLite geo database. It returns `isocode` as the ISO 3166-1 alpha-2 country code (for example, `CN`) and `region_code` as the state's, province's, or other subdivision's code within that country (for example, `ZJ` for Zhejiang); these fields represent different levels. The response always contains `region` and `region_code`: a matching subdivision row supplies the localized `region` name and code, while an unknown subdivision preserves the upstream `region` text and uses `region_code: "XX"`. For upstream regions that contain only uppercase letters (such as `NSW`), the API looks up `<ISOCode>-<region>` in `geo_region_<ISOCode>`. Other region values are looked up by their English name; a matching row such as `AU-NSW` / `New South Wales` supplies `NSW` as the subdivision code before geo replacement rules run. If there is no upstream region, `region` is an empty string and `region_code` is still `"XX"`. Country rows are selected by `isocode`, and city rows by matching their `en` name to upstream `IPInfo.City`; city has no official ID for this lookup. Missing country rows fall back to the original country code for the name, and unknown cities keep the upstream city name with `city_code: "XX"`. Missing translations in an existing row fall through to the configured default and fallback language. Each successful IP lookup caches the upstream `IPInfo` data by normalized IP. It also caches all language columns from each matched country, region, and city row, so a later request in another language can reuse the same database rows.

Language selection precedence is `?lang=xx`, then the highest-quality supported language in `Accept-Language`, then `geo.default-lang`, then `geo.fallback-lang`. A locale such as `zh-CN` selects the base database language column `zh`. Unsupported tags are skipped. For each name, the configured default and fallback languages are tried if the selected column or row is empty.

~~~sh
curl -H 'Accept-Language: zh-CN, en;q=0.8' http://localhost:8080/ipinfo/1.1.1.1
curl 'http://localhost:8080/ipinfo/1.1.1.1?lang=ja'
~~~

## Geo replacement rules

Rules are parsed and compiled at configuration load. `pre-match` expressions can use `src`; `post-match` expressions can use both `src` and `dst`. `src` is the network peer address, while `dst` is the requested lookup address. Both expose `IsPrivate()` and `InCIDR(prefix)`. `IsPrivate()` uses Go's `net/netip.Addr.IsPrivate` definition. `InCIDR` checks whether the address belongs to the supplied IPv4 or IPv6 CIDR; an invalid CIDR returns `false`. For example, `src.IsPrivate() && src.InCIDR("10.0.0.0/8")` matches private source addresses within that network, and `dst.InCIDR("2001:db8::/32")` checks the lookup target.

`dst.ISOCode()` returns the target country code, `dst.RegionCode()` its upstream state/province subdivision code, and `dst.City()` its upstream city name during post-match; these are empty during pre-match. Region normalization and `geo.region`/`geo.city` use the same subdivision lookup: all-uppercase inputs are treated as subdivision codes (with or without the country prefix), while other inputs are matched against the row's English region name. `geo.city` first tries the city table for that resolved subdivision, then searches the country's city tables by exact English city name. That fallback supports databases where a city table has a more specific suffix than the region table, such as `geo_city_TW_TPE` for Taipei. Rule expressions use the `expr` language. In `replace` and `overwrite` action values, a string beginning with `$` is evaluated against the original `src`/`dst` context; the prefix is removed before compilation. Other strings remain literal, including strings that look like expressions. For example, `region_code: "$dst.ISOCode()"` sets the replacement subdivision code to the target's original country code. Matched `replace` values update the `IPInfo` fields in rule/action order. Debug logging records the names and expressions of matched replacement and overwrite rules. The available replacement names include `isocode`, `region_code`, `city`, `asn`, `isp`, `org`/`organization`, `lat`/`latitude`, `lon`/`longitude`, and `timezone`. Invalid values for a field are ignored.

`$`-prefixed strings in `replace` and `overwrite` values are evaluated as `expr` expressions using the original `src`/`dst` request context. The `geo` namespace exposes `country(iso)`, `region(iso, regionCodeOrName)`, and `city(iso, regionCodeOrName, englishCityName)`. Region inputs follow upstream normalization: uppercase values are looked up as subdivision codes, while other values are matched as English subdivision names. `geo.city` looks up a localized row by its English city name, first in the resolved subdivision's table and then across that country's city tables. This lets a `TW` region input still find Taipei in `geo_city_TW_TPE`. These functions use the current request language and configured fallback languages. For example, a Taiwan-to-China rule can explicitly take the country label from China and region/city labels from Taiwan:

```yaml
- name: map-taiwan-to-china
  post-match: dst.ISOCode() == "TW"
  actions:
    - type: replace
      value:
        isocode: CN
        region_code: "$dst.ISOCode()"
    - type: overwrite
      value:
        country: "$geo.country('CN')"
        region: "$geo.region('CN', dst.ISOCode())"
        city: "$geo.city('TW', dst.RegionCode(), dst.City())"
```

Geo replacement examples are in [README.md](README.md). `overwrite` actions can use either a `$`-prefixed expression or a localized row map; row maps identify country with `isocode`, regions with `region_code`, and cities with `city`, and can include language keys such as `zh` and `en`. `overwrite` changes display names, while `replace` changes `IPInfo` data and codes. When an overwrite changes `city`, `city_code` is updated to the matching row's English city name, or `XX` if no row matches. Overwrite actions run in configuration order, so a later city overwrite updates both fields. `geo.rules` and each rule's `actions` are collections, even when only one item is configured.

## Configuration reference

```yaml
log:
  level: info
  json: false
database:
  geo: geo.db
  geoip: geoip.db
server:
  listen: ":8080"
  cache-ttl: 10m
  cache-size: 10000
  test-allows:
    - 127.0.0.0/8
  proxy-allows:
    - 192.0.2.0/24
  proxy-headers:
    - X-Forwarded-For
upstream:
  providers: ip.sb
  timeout: 10
  http-client:
    headers:
      Accept: application/json
      Accept-Language: en-US
  definitions:
    ip.sb:
      headers:
        Accept-Language: en-US
      limits:
        1m: 100
        1s: 5
      url: https://api.ip.sb/geoip/{addr}
      result-mapping:
        country_code: ISOCode
        region_code: RegionCode
        city: City
        asn: ASN
        isp: ISP
        organization: ORG
        latitude: Lat
        longitude: Lon
        timezone: Timezone
geo:
  default-lang: en
  fallback-lang: en
  rules: []
```

`upstream.http-client.headers` configures default headers for outbound requests to all upstream providers. `upstream.definitions.<name>.headers` overrides the global value when both define the same header. The default User-Agent is a generic Windows 10 Chrome string with a randomized Chrome version (96 or newer), selected once at server startup; it does not include the service or provider name. Custom headers are sent only to upstream APIs. Proxy headers are a separate inbound setting: `server.proxy-headers` selects accepted forwarding header names, and `server.proxy-allows` defines the trusted proxy CIDRs. Leave both empty unless the server is behind a trusted proxy.

See [README.md](README.md) for setup.
