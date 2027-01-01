# Test a provider contract

Run the commands from the service directory for the version you want to test,
such as `catalog/v1`. Use `--path` and `--config-path` to select that directory
when running from elsewhere.

## Publish consumer expectations

In the consumer's `keploy.yml`, map the provider name to the exact request URLs
in the recorded HTTP mocks.

```yaml
contract:
  mappings:
    self: shop
    servicesMapping:
      catalog:
        - http://example.com/users
```

Run `keploy contract generate` in the consumer checkout. Place the checkout
under `../VirtualCPR/` relative to the provider directory. Keploy reads
`keploy/schema/serviceMappings.yaml` and
`keploy/schema/mocks/catalog/<test-set>/mocks.yaml` from that checkout.
Review generated examples and headers for sensitive data before sharing them.

## Check the provider

Set the provider's name in its `keploy.yml`.

```yaml
contract:
  driven: provider
  mappings:
    self: catalog
```

Run `keploy contract test` to generate provider schemas from recorded HTTP
tests, download consumer expectations, and validate them. The same steps can
run separately.

```bash
keploy contract generate --driven provider --tests test-set-0
keploy contract download --driven provider --services shop
keploy contract test --driven provider --generate=false --download=false
```

Omit the filters to include all test sets and all consumers that map `catalog`.
The provider directory contains the following files after these commands.

```text
keploy/test-set-0/tests/test-1.yaml
tests/contracts/
  provider/test-set-0/test-1.yaml
  consumer/shop/orders/mocks.yaml
  provider-files.yaml
  consumer-files.yaml
```

Each file list names the contracts from the last successful generation or
download, including any filters. This keeps older files from masking a removed
endpoint. To use hand-written OpenAPI 3.0 contracts, place YAML files under the
corresponding role directory and disable that step. Without a file list, Keploy
reads every YAML document under that role. With a list, include each desired
file in it using a path relative to the role directory.

## Interpret the result

Each consumer method, path, and response status needs a compatible provider
operation. Keploy checks path and query parameters, request headers, request
bodies, and response fields, including nested objects and array items.
Header names are case-insensitive. Keploy permits extra response fields and
accepts both `integer` and `number` for numeric recordings.

- A provider must accept every request value the consumer can send. Adding an
  optional request body is compatible. Requiring a previously optional body,
  field, header, or parameter breaks the contract.
- A provider must guarantee every response field the consumer requires.
  Changing a required field to optional breaks that guarantee.
- For an `enum`, the provider can expand accepted request values or narrow
  possible response values. The reverse changes can break consumers.

Keploy reads these constraints from the OpenAPI schemas. To specify a list of
allowed values or required JSON fields that a recording cannot establish, edit
the provider contract and use `--generate=false`.

A missing endpoint counts as missed. An incompatible operation counts as failed
and the warning identifies the closest provider contract and the mismatch.
Either result causes a nonzero exit. Empty, unreadable, or invalid contract
inputs also stop validation.

## Track contract testing work

The [contract testing tracker](https://github.com/keploy/keploy/issues/2543)
links these related issues.

| Issue | Scope |
| --- | --- |
| [#2586](https://github.com/keploy/keploy/issues/2586) | Implemented here. Provider generation, consumer downloads, compatibility checks, and offline validation. |
| [#2564](https://github.com/keploy/keploy/issues/2564) | Follow-up for configuring the shared repository location. |
| [#2583](https://github.com/keploy/keploy/issues/2583) | Follow-up for consumer-driven testing. |
| [#2585](https://github.com/keploy/keploy/issues/2585) | Follow-up for unified schema management across services. |
| [#2594](https://github.com/keploy/keploy/issues/2594) | Follow-up for shared scoring and reporting across both modes. |
