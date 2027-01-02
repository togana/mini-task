# Changelog

## [v0.5.4](https://github.com/togana/mini-task/compare/v0.5.3...v0.5.4) - 2027-01-02

- ci: bump jdx/mise-action from 5.6.2 to 5.8.0 in the actions group by @dependabot[bot] in https://github.com/togana/mini-task/pull/30

## [v0.5.3](https://github.com/togana/mini-task/compare/v0.5.2...v0.5.3) - 2027-01-01

- chore: mini-task のフックを、コミットしない settings.local.json に移す by @togana in https://github.com/togana/mini-task/pull/27
- ci: bump the actions group with 2 updates by @dependabot[bot] in https://github.com/togana/mini-task/pull/29

## [v0.5.2](https://github.com/togana/mini-task/compare/v0.5.1...v0.5.2) - 2026-12-23

- feat: setup claude に --scope local を足し、フックをコミットせずに入れられるようにする by @togana in https://github.com/togana/mini-task/pull/25

## [v0.5.1](https://github.com/togana/mini-task/compare/v0.5.0...v0.5.1) - 2026-12-22

- feat: PR に経緯を貼る前に秘密を伏せるよう、prime で案内する by @togana in https://github.com/togana/mini-task/pull/23

## [v0.5.0](https://github.com/togana/mini-task/compare/v0.4.0...v0.5.0) - 2026-12-22

- feat: タスクと決定ログを git のブランチで共有する sync をなくす by @togana in https://github.com/togana/mini-task/pull/21

## [v0.4.0](https://github.com/togana/mini-task/compare/v0.3.1...v0.4.0) - 2026-12-20

- refactor(report): 節を表にし、決定ログまわりの重複とコメントを消す by @togana in https://github.com/togana/mini-task/pull/18
- feat: 同期の失敗が続いたら prime で知らせる by @togana in https://github.com/togana/mini-task/pull/20

## [v0.3.1](https://github.com/togana/mini-task/compare/v0.3.0...v0.3.1) - 2026-12-20

- fix: Markdown の出力で、記憶から移った決定の ID を出さない by @togana in https://github.com/togana/mini-task/pull/16

## [v0.3.0](https://github.com/togana/mini-task/compare/v0.2.1...v0.3.0) - 2026-12-20

- feat: 記憶を書き換えない決定ログにまとめ、PR 用の log --markdown と日報の report を足す by @togana in https://github.com/togana/mini-task/pull/14

## [v0.2.1](https://github.com/togana/mini-task/compare/v0.2.0...v0.2.1) - 2026-12-20

- chore(claude): ターンの終わりに mini-task sync を回す by @togana in https://github.com/togana/mini-task/pull/11
- fix(prime): DB が無い時だけ init を勧め、ほかは開けない理由を出す by @togana in https://github.com/togana/mini-task/pull/13

## [v0.2.0](https://github.com/togana/mini-task/compare/v0.1.1...v0.2.0) - 2026-12-19

- chore: mini-task 自身でも mini-task でタスクを管理する by @togana in https://github.com/togana/mini-task/pull/7
- feat(store): タスク ID をマシン間でぶつからない ref にする by @togana in https://github.com/togana/mini-task/pull/9
- feat(sync): JSONL と専用ブランチでタスクと記憶をマシン間で共有する by @togana in https://github.com/togana/mini-task/pull/10

## [v0.1.1](https://github.com/togana/mini-task/compare/v0.1.0...v0.1.1) - 2026-12-19

- chore: mise で Go 1.27.5 を指定 by @togana in https://github.com/togana/mini-task/pull/4
- refactor(store): 使われない互換処理・重複・言い直しのコメントを消す by @togana in https://github.com/togana/mini-task/pull/6

## [v0.1.0](https://github.com/togana/mini-task/commits/v0.1.0) - 2026-12-19

- ci: tagpr でリリースし、go install で配る流れを追加 by @togana in https://github.com/togana/mini-task/pull/1
- ci: bump jdx/mise-action from 5.6.0 to 5.6.2 in the actions group by @dependabot[bot] in https://github.com/togana/mini-task/pull/2
