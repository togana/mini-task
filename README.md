# mini-task

並列に動くコーディングエージェント向けの、依存関係つきタスク管理 CLI です。

- 常駐プロセスなし。コマンドごとに起動して終了します。
- データは SQLite 1 ファイル。同じリポジトリの worktree はすべて同じファイルを見ます。
- ほかのマシンとは、git の専用ブランチを通して共有できます（`mini-task sync`）。
- cgo なしのワンバイナリー（SQLite は pure Go の `modernc.org/sqlite`）。

## インストール

```bash
CGO_ENABLED=0 go install github.com/togana/mini-task@latest
```

`@latest` は最新のリリース（タグ）です。版を決めるなら `@v0.1.0` のように指定します。
`$(go env GOPATH)/bin`（ふつうは `~/go/bin`）に入るので、そこに `PATH` を通してください。
入った版は `mini-task version` で確かめられます。

手元のソースからビルドする場合:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o mini-task .
```

できた `mini-task` を `PATH` の通った場所に置きます。

## 使い始める

```bash
mini-task init            # DB を作り、AGENTS.md に使い方を追記
mini-task setup claude    # Claude Code のフックを .claude/settings.json に追加
```

`AGENTS.md` と `.claude/settings.json` は実行した worktree に書かれます。
他の worktree でも効かせるにはコミットしてください。DB（`.mini-task/`）は自動で git の管理外になります。

`setup claude` が入れるフックは 3 つです。

| タイミング | コマンド | 役割 |
| --- | --- | --- |
| セッション開始 | `mini-task prime --hook` | 手順・担当中のタスク・生きている決定をコンテキストに入れる（共有していれば先に同期する） |
| ツール実行のたび | `mini-task heartbeat --quiet` | 担当中のタスクのリースを延長する |
| ターンの終わり | `mini-task sync --quiet \|\| true` | ほかのマシンと同期する（[マシン間の共有](#マシン間の共有)を始めるまでは何もしない） |

どれも失敗してもエージェントを止めません。まだ `mini-task init` していないクローンでは、
セッション開始時に「`mini-task init` を実行してください」と 1 行だけ出ます。
フックは `PATH` 上の `mini-task` を呼ぶので、使う人全員のマシンにインストールが必要です。

## 基本の流れ

```bash
mini-task create "スキーマ設計" -p 1                # mt-k3xq7d ができたとする
mini-task create "API 実装" --needs mt-k3xq7d      # mt-k3xq7d が終わるまで着手不可
mini-task ready                                    # いま着手できるもの
mini-task ready --claim --json                     # 先頭を 1 件取る（なければ null）
mini-task close mt-k3xq7d --reason "マージ済み"     # 完了。ブロックが外れたものを表示
```

タスクの ID は `mt-` と、英小文字と数字の 6 文字です。ほかのマシンで作ったタスクとぶつからないよう、ランダムに決めます。
大文字でも、`mt-` を省いても指定できます（`K3XQ7D` など）。
前の版で作ったタスクは、`mt-1` のような番号の ID のまま使えます。
新しい版で一度開いた DB は、前の版の mini-task では開けなくなります。

エージェントには、セッション開始時に `prime` で次の 2 つの手順が渡ります。

- **普通に依頼したとき**: 依頼をまず `create` でタスクに分け、自分で作ったタスクを `claim <id>` → 作業 → `close` の順に片付け、最後に終わったものと残っているものを報告します。途中で分かれ道を選んだら、その場で `decide` に残します。依頼する側が mini-task に触れる必要はありません。ちょっとした質問や小さすぎる変更は記録しません。
- **「溜まっているタスクを片付けて」と頼んだとき**: `ready --claim` → 作業 → `close` を、取れるものがなくなるまで繰り返します。並列エージェントはこちらで動かします。

## コマンド

| 分類 | コマンド |
| --- | --- |
| 準備 | `init` `setup claude` `where` |
| タスク | `create` `show` `list` `update` `close` `reopen` |
| 依存 | `dep add <task> <blocker>` `dep rm <task> <blocker>` |
| 並列 | `ready [--claim]` `claim <id>` `heartbeat [id]` `release <id>` `reclaim` |
| 決定ログ | `decide` `decisions` `forget` `log` `prime` |
| 報告 | `log --markdown` `report` |
| 共有 | `sync` |
| 古い名前 | `remember`（`--task` なしの `decide`）`memories`（`decisions` と同じ） |

全コマンドに `--json` と `--actor` が付きます。フラグは引数の前後どちらに置いても構いません。
各コマンドのフラグは `mini-task <command> -h` で確認できます。

## 決定ログ

作業の途中で決めたこと（分かれ道）を、理由と時刻つきで 1 行ずつ積みます。
1 行は「決めたこと・理由・（任意で）タスク・証拠・キー・覆す決定」と、時刻と actor です。

```bash
mini-task decide "SQLite にする" --why "サーバーが要らない。Postgres は運用が重い" --task mt-k3xq7d --evidence "PR #12"
mini-task decide "タグは vX.Y.Z" --why "go install が拾える形" --key tags     # タスクに紐づかない決定
mini-task decide "Postgres にする" --why "同時書き込みでロックが詰まった" --supersedes md-4f2kqa
mini-task forget tags                     # 打ち消しの行を足す
mini-task decisions                       # 生きている決定（--all で覆された分も、--task で絞る）
mini-task log --since 7d                  # タスクの作成・close と決定を 1 本の時系列で
```

- 行は書き換えず、消しません。覆す時は、覆す先を指す新しい行を足します。ほかの行に覆されていない決定が「生きている決定」です。
- `--key` が同じ生きている決定があれば、自動でそれを覆します。`--supersedes` だけの時は、覆す先のキーを引き継ぎます。
- `forget <key|id>` は、行を消さずに打ち消しの行を足します。
- 決定の ID は `md-` と英小文字・数字 6 文字です。タスクの ID と同じく、ほかのマシンとぶつからないようランダムに決めます。
- `--why` は必須です。`remember "..."` は、`--task` を付けず `--why` を任意にした `decide` です（前の版の名前を残しています）。
- `prime` が出すのは、タスクに紐づかない生きている決定と、自分が着手中のタスクの生きている決定だけです。閉じたタスクの決定は `log` で見ます。
- `close` の時にそのタスクの決定が 1 件もないと、`decide` で残すよう 1 行出します。close は止めません（`--json` では `decisions` に件数が入ります）。
- `log` は、タスクの最後の close だけを出します。`reopen` すると前の close の時刻と理由は消えます。

前の版の「記憶」（`remember`）は、DB を新しい版で開いた時に決定ログに移ります。
本文が決めたことに、キーはそのまま、`forget` 済みのものは打ち消された決定になります。

### PR に経緯を貼る

```bash
mini-task log --task mt-k3xq7d --task mt-p2c9zd --markdown
```

タスクごとに、close の理由と、生きている決定を Markdown で出します。PR の本文にそのまま貼れます。
覆された決定と、タスクや決定の ID は出しません。`--task` は繰り返すかカンマ区切りで並べます。

### 日報

```bash
mini-task report                  # 直近 1 日
mini-task report --since 7d --markdown
```

その期間に終わったこと（close の理由つき）、その期間の生きている決定、着手中のもの、
ブロッカーで待っているものを並べます。要約はしません。文章に整えたい時は、出力を自分で `claude -p` などに渡してください。
`--markdown` の見出しはリポジトリの名前です（worktree の名前ではありません）。

いくつものリポジトリの日報は、mini-task の機能ではなく、シェルでつなげます。
DB の無いリポジトリと、言うことが何もないリポジトリでは、何も出さずに成功します。

```bash
for repo in $(ghq list -p); do (cd "$repo" && mini-task report --markdown); done > report.md
claude -p "これを日報の文章に整えて" < report.md
```

## 時刻

タスクは作成・着手・完了の時刻を持ちます（`--json` では `created_at` `started_at` `closed_at`）。

```bash
mini-task list                    # 着手中のタスクに「@担当 for 経過時間」を表示
mini-task list --sort created     # 作成が古い順
mini-task list --sort started     # 着手が古い順（未着手は最後）
mini-task show mt-k3xq7d          # 作成・着手・完了の時刻と、かかった時間
```

着手時刻は claim のたびに付け直され、`release` や回収で消えます。完了後は残ります。

## 並列実行の仕組み

- **claim は原子的**: 着手できるのは `open` でブロッカーのないタスクだけです。同時に取りに来ても成功するのは 1 体です。
- **リース**: claim には期限が付きます（既定 30 分、`--ttl` で変更）。
- **heartbeat**: 期限を延長します。id を省くと自分が持つ全タスクが対象です。`setup claude` はツール実行のたびにこれを呼ぶフックを入れます。
- **reclaim**: 期限切れから猶予（既定 10 分）を過ぎたタスクを `open` に戻します。`ready` を呼ぶたびに自動で行われるので、タイマーは不要です。
- 回収されたタスクに `heartbeat <id>` すると失敗し、元の担当に「作業をやめる」よう伝わります。

### actor（誰が作業しているか）

`--actor`、`MINI_TASK_ACTOR`、worktree のディレクトリ名の順で決まります。
1 エージェント 1 worktree なら自動で別名になります。
同じ worktree で複数のエージェントを動かす場合は、`MINI_TASK_ACTOR` を個別に設定してください。
同名でも claim の重複は起きませんが、`heartbeat` と `close` の持ち主チェックが効かなくなります。

## マシン間の共有

タスクと決定ログは、`origin` の専用ブランチ `mini-task-sync` を通して、ほかのマシンと共有できます。
DB はこれまでどおり、マシンごとの SQLite です。

```bash
mini-task sync    # 最初の 1 回でブランチができる。あとは手で実行しても構わない
```

- 始めるときは、どれか 1 台で `mini-task sync` を実行します。`origin` に `mini-task-sync` ブランチができます。
- ほかのマシンは、`mini-task init` で DB を作り、clone か fetch でこのブランチを受け取れば、あとはフックが同期します。セッション開始時とターンの終わりごとです。
- 前の版の `setup claude` で入れたフックには、ターンの終わりの同期がありません。もう一度 `mini-task setup claude` を実行して、`.claude/settings.json` をコミットしてください。
- ブランチを作るまで、フックは何もしません。共有しないリポジトリには何も起きません。
- オフラインや認証切れで失敗しても、フックは止まらず、その場では何も出しません。
  ただし、続けて 3 回失敗した時か、最後の成功から 24 時間以上経っても失敗している時は、`prime` がワークフローの文の前に 1 行で知らせます。
  いつから失敗しているかと、最後の失敗の内容が出ます。詳しくは `mini-task sync` を手で実行すると分かります。1 回成功すれば、次の `prime` からは出ません。
  下の番号の ID がぶつかって止まった時は、その原因を 1 行で知らせます。
- 同期の結果(最後に試した時刻、最後の成功、続けて失敗した回数、最後の失敗の内容)は、マシンごとに DB に残ります。ブランチには流れません。`prime --json` の `sync` で見られます。
- ブランチには `tasks.jsonl` と `decisions.jsonl` だけが入ります。作業ツリーや今のブランチには触りません。

共有されるもの:

- タスク（依存を含む）と決定ログです。決定は書き換えないので、取り込みは ID で足し合わせるだけです。`forget` の打ち消しも 1 行として届きます。
- claim のリースは共有しません。ほかのマシンで着手中のタスクは `list` に「@担当」で出ますが、このマシンでは回収しません。
- このマシンで claim したタスクには、必ずリースがあります。リースのない着手中のタスクは、ほかのマシンの claim です。
  actor の名前が同じでも、このマシンのものにはなりません。`heartbeat` はリースを延ばさず、`prime` の「Your claimed tasks」にも出ません。
  `close` と `release` には `--force` が要ります。
- 着手中のタスクをほかのマシンで書き換えても、claim したマシンのリースはそのまま残ります。

気をつけること:

- 同じタスクを 2 台で変えたら、後から変えた方が残ります。同じ秒なら、どちらのマシンでも同じ方が残ります。
- 2 台が同じ決定を別々に覆して生きている決定が 2 つ以上になった時と、同じキーの生きている決定が 2 台で別々にできた時は、`sync` が警告を出します。
  どちらを残すかは決めません。両方を `--supersedes` で指す（キーなら同じ `--key` で）`decide` を 1 回すれば、1 つにまとまります。
- claim はマシンをまたいでは排他になりません。同期する前なら、2 台が同じタスクを claim できてしまいます。同期すると片方の claim だけが残ります。
- 2 台の依存を合わせると輪になる時は、一番古いタスクの依存を 1 つ外して、警告を出します。
- 決定ログを持つ版にする時は、共有しているマシンをすべて上げてください。新しい版は `memories.jsonl` を読んで決定ログに移し、ブランチからは消します。
  前の版のマシンが同期すると、ブランチの `decisions.jsonl` が消えます（新しい版の次の同期で戻ります）。前の版の側には決定ログが届きません。
  上げる前に、全マシンで一度 `mini-task sync` して記憶を揃えてください。揃わないまま上げると、キー付きの記憶は同じキーの生きている決定が 2 つになって警告が出ます。
  片方だけで `forget` した記憶は、もう片方の決定が生きたまま残ります（警告は出ません）。
- 前の版で作った `mt-1` のような番号の ID は、別々のマシンで同じ番号ができます。同じ番号の別のタスクが両方にあると、`sync` は何も取り込まずに止まります。
  番号の ID のタスクがある DB は 1 台だけにして、ほかのマシンは新しく `init` した DB から共有を始めてください。

## 環境変数

| 変数 | 意味 | 既定 |
| --- | --- | --- |
| `MINI_TASK_DIR` | DB を置くディレクトリ | メインのリポジトリ直下の `.mini-task` |
| `MINI_TASK_ACTOR` | 作業者名 | worktree のディレクトリ名 |
| `MINI_TASK_TTL` | claim のリース長 | `30m` |
| `MINI_TASK_GRACE` | 期限切れから回収までの猶予 | `10m` |

git の外では、カレントディレクトリから上に向かって `.mini-task` を探します。

## 入れていないもの

HTTP バックエンド、外部トラッカー連携、
コメント、ラベル、親子関係（epic）は入れていません。依存は「先に終わるまで待つ」の 1 種類です。

## テスト

```bash
go test -race ./...
```

## リリース

[tagpr](https://github.com/Songmu/tagpr) で出します（`.github/workflows/release.yml`）。

1. main に push すると、tagpr が次のリリースの PR を作ります（あれば更新します）。
2. その PR をマージすると、タグを打ち、GitHub のリリースを作ります。それで `go install ...@latest` から入るようになります。

- バージョンは SemVer です。リリース PR に `tagpr:minor` か `tagpr:major` のラベルを付けると上げ幅が変わります（付けなければパッチ）。リリース PR の `version.go` を直接書き換えても構いません。
- 一度 push したタグは消したり付け直したりしないでください。Go のモジュールのプロキシが、その版の中身を覚え続けます。
- ビルド済みのバイナリーは付けません（署名もしません）。`go install` は使う人のマシンでビルドするので不要です。

### 最初に一度だけ

- tagpr 用の GitHub App をこのリポジトリに入れ、variables に `TAGPR_APP_CLIENT_ID`、secrets に `TAGPR_APP_PRIVATE_KEY`（.pem の中身）を登録します。
  GITHUB_TOKEN で作ったリリース PR では check が動かないので、App のトークンを使います。
- リポジトリの設定で「Allow auto-merge」を有効にし、main のルールで `check` を必須にします。Dependabot の PR は check が通ってから自動でマージされます。
- 最初のリリースは `version.go` の `0.1.0` がそのまま使われ、`v0.1.0` になります。念のため、最初のリリース PR の `version.go` を見てからマージしてください。
