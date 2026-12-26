# Litmus site

One static page, `index.html`. There is no build step: open the file in a browser, or serve this folder from any static host.

## The grid is real
The 15 squares, their line numbers and the tests that caught them come from running Litmus on `example/checkout-total`, a small pull request whose tests never try an order of exactly $100. To reproduce it (build `plugins/lang-ts` first):

```bash
go run ./cmd/litmus eval --no-llm --strict --suite site/example
```

The per-mutation results are in `.litmus/eval/traces/checkout-total.json`. If the example or the mutation rules change, update the squares and the "15" in the headline.

## Before launch
- Point the "Install on GitHub" button in the setup section at the GitHub App. It links to the repository for now.
- The setup steps describe the planned app, which is not built yet.
