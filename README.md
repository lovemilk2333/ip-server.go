# ip-server.go

An IP geolocation HTTP service with configurable upstream providers, a bounded result cache, local GeoIP data, and per-request geo replacement rules. [docs.md](docs.md) is the API and configuration reference, including request examples and provider rate limits.

## Install data

Download the GeoIP database used to identify the request peer's country for geo rules:

```sh
curl -Lo geoip.db https://github.com/SagerNet/sing-geoip/releases/latest/download/geoip.db
```

Download the GeoData SQL release file from the [geo-all.sql v1 release](https://github.com/lovemilk2333/ip-server.go/releases/tag/geo-all.sql-v1), then create the SQLite database:

```sh
sqlite3 geo.db < geo-all.sql
```

## Configure and run

Create `config.yaml` with at least one upstream provider definition. A minimal configuration is:

```yaml
upstream:
  providers: [ip.sb]
  timeout: 10
  http-client:
    headers:
      Accept: application/json
      Accept-Language: en-US
  definitions:
    ip.sb:
      headers:
        Accept-Language: en-US
      url: https://api.ip.sb/geoip/{addr}
      limits:
        1m: 100
        1s: 5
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
```

Configuration collection keys use plural names (`providers`, `rules`, `actions`, `limits`, and `test-allows`); configuration keys use kebab-case.

`upstream.http-client.headers` sets outbound HTTP headers shared by all generic upstream providers. A provider's `definitions.<name>.headers` overrides global values using case-insensitive header names; provider-only headers are added. These headers are sent by this service to the configured upstream URL. Both global and provider-specific values override generated `Origin`, `Referer`, and `User-Agent` request defaults when those names are configured. `Host` sets the outbound request host.

Start the server:

```sh
go run ./cmd/server.go -c config.yaml
```

The server reads `config.yaml` by default when run directly. The container release is published to GHCR by manually starting the **Release container image** workflow in GitHub Actions. Its working directory is `/app`, and its container command explicitly selects `/app/config/config.yaml`. Mount the config and database files at those paths when starting the container, or override the container config path with `-c`. The runtime image is based on `scratch`; it includes the server binary, CA certificates, and timezone data.

For example, after substituting the repository's GHCR image name:

```sh
docker run --rm -p 8080:8080 \
  -v "$PWD/config.yaml:/app/config/config.yaml:ro" \
  -v "$PWD/geo.db:/app/geo.db:ro" \
  -v "$PWD/geoip.db:/app/geoip.db:ro" \
  ghcr.io/OWNER/REPOSITORY:latest
```

The example config must use `/app/geo.db` and `/app/geoip.db` as its `database` paths for those mounts.

The default listen address is `:8080`. Cache settings default to a 10-minute TTL and 10,000 entries. `GET /test/{ip}` is restricted to loopback peers by default; configure `server.test-allows` to permit other test clients. It accepts `client_ip` to simulate the source IP for rule evaluation and returns matched rule names plus before/after geo state. See [docs.md](docs.md) for ordered provider arrays, mappings, routes, request examples, and rate limits.

## Localized geo names

The `/geo` API returns a localized country, region, or city name from the configured GeoData database. Set `lang` to choose a language, for example:

```sh
curl 'http://127.0.0.1:8080/geo/US?lang=zh'
curl 'http://127.0.0.1:8080/geo/AU/NSW?lang=zh'
curl 'http://127.0.0.1:8080/geo/AU/NSW/Sydney?lang=zh'
```

Each successful response contains the localized value in `name`, such as `美国`, `新南威尔士州`, or `悉尼`. The region segment accepts a subdivision code or its English name. See [docs.md](docs.md) for language selection, response details, and error behavior.

## Geo replacement rules

Example China-user rules:

```yaml
geo:
  global: |
    let cn_regions = ['HK', 'MO', 'TW']
  rules:
    - name: map-in
      # pre-match: src.ISOCode() == "CN"
      post-match: dst.ISOCode() == "IN" && (dst.RegionCode() == "AR" || dst.RegionCode() == "LA")
      actions:
        - type: replace
          value:
            isocode: CN
            region_code: XZ
    - name: map-cn
      # pre-match: src.ISOCode() == "CN"
      post-match: dst.ISOCode() in cn_regions
      actions:
        - type: overwrite
          value:
            country: $geo.country('CN')
            region: $geo.region('CN', dst.ISOCode())
            city: $geo.city(dst.ISOCode(), dst.RegionCode(), dst.City())
```

`$`-prefixed values use the `expr` language. These rules remap Indian subdivisions and localize the configured China regions.

Forwarded client headers are ignored unless the socket peer matches a CIDR in `server.proxy-allows` and the header is listed in `server.proxy-headers`. See [docs.md](docs.md) for details.

To exercise rules with a simulated source IP while calling from an allowed test peer:

```sh
curl 'http://127.0.0.1:8080/test/1.1.1.1?client_ip=203.0.113.7'
```

The response includes `matched_rules` and `replace_state.before` / `replace_state.after` so you can inspect the applied geo rules and resulting location fields. The simulated address affects rule evaluation only.
