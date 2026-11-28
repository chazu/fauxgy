# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com).

## [Unreleased]

### Added

- Run axo without the Antigravity CLI: fauxgy accepts the `agy -p` command line that axo uses, sends the work to the DeepSeek API, and prints agy's stream-json events.
- Let the model run only the programs that `--settings` allows, started directly with no shell, so an axo worker can reach its AX task through `ax ssh` and nothing else on the host.
- Return a JSON object that fits `--json-schema` as `structured_output`, with up to three repair requests when the reply does not fit.
- Record each reply, each command and the token counts in the file named by `FAUXGY_LOG`.
