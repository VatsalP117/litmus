# Litmus site

One static page, `index.html`. There is no build step: open the file in a browser, or serve this folder from any static host.

## Where the examples come from
Every example is a finding Litmus makes in the eval suite: `nan-average` (top of the page, with the code shortened), `missing-auth`, `weak-tests`, `openpr-collision` and `test-gaming`, all in `evals/traps/`. The last check quotes an LLM finding on the real `es-toolkit-pullat-negative` PR, confirmed by running the code. If you change one, keep it to something Litmus really reports.

The research section lists the published work behind each kind of check. Litmus reimplements the ideas; it does not use the authors' code.

## Before launch
- Point the "Install on GitHub" button in the setup section at the GitHub App. It links to the repository for now.
- The setup steps describe the planned app, which is not built yet.
