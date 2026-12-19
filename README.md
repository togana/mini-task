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
| セッション開始 | `mini-task prime --hook` | 手順・担当中のタスク・記憶をコンテキストに入れる（共有していれば先に同期する） |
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

- **普通に依頼したとき**: 依頼をまず `create` でタスクに分け、自分で作ったタスクを `claim <id>` → 作業 → `close` の順に片付け、最後に終わったものと残っているものを報告します。依頼する側が mini-task に触れる必要はありません。ちょっとした質問や小さすぎる変更は記録しません。
- **「溜まっているタスクを片付けて」と頼んだとき**: `ready --claim` → 作業 → `close` を、取れるものがなくなるまで繰り返します。並列エージェントはこちらで動かします。

## コマンド

| 分類 | コマンド |
| --- | --- |
| 準備 | `init` `setup claude` `where` |
| タスク | `create` `show` `list` `update` `close` `reopen` |
| 依存 | `dep add <task> <blocker>` `dep rm <task> <blocker>` |
| 並列 | `ready [--claim]` `claim <id>` `heartbeat [id]` `release <id>` `reclaim` |
| 記憶 | `remember` `forget` `memories` `prime` |
| 共有 | `sync` |

全コマンドに `--json` と `--actor` が付きます。フラグは引数の前後どちらに置いても構いません。
各コマンドのフラグは `mini-task <command> -h` で確認できます。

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

タスクと記憶は、`origin` の専用ブランチ `mini-task-sync` を通して、ほかのマシンと共有できます。
DB はこれまでどおり、マシンごとの SQLite です。

```bash
mini-task sync    # 最初の 1 回でブランチができる。あとは手で実行しても構わない
```

- 始めるときは、どれか 1 台で `mini-task sync` を実行します。`origin` に `mini-task-sync` ブランチができます。
- ほかのマシンは、`mini-task init` で DB を作り、clone か fetch でこのブランチを受け取れば、あとはフックが同期します。セッション開始時とターンの終わりごとです。
- 前の版の `setup claude` で入れたフックには、ターンの終わりの同期がありません。もう一度 `mini-task setup claude` を実行して、`.claude/settings.json` をコミットしてください。
- ブランチを作るまで、フックは何もしません。共有しないリポジトリには何も起きません。
- オフラインなどで失敗しても、フックは何も出しません。うまくいくかは `mini-task sync` を手で実行すると分かります。
  ただし、下の番号の ID がぶつかって止まった時は、セッション開始時の `prime` が 1 行で知らせます。
- ブランチには `tasks.jsonl` と `memories.jsonl` だけが入ります。作業ツリーや今のブランチには触りません。

共有されるもの:

- タスク（依存を含む）と記憶です。`forget` した記憶は、ほかのマシンからも消えます。
- claim のリースは共有しません。ほかのマシンで着手中のタスクは `list` に「@担当」で出ますが、このマシンでは回収しません。
- このマシンで claim したタスクには、必ずリースがあります。リースのない着手中のタスクは、ほかのマシンの claim です。
  actor の名前が同じでも、このマシンのものにはなりません。`heartbeat` はリースを延ばさず、`prime` の「Your claimed tasks」にも出ません。
  `close` と `release` には `--force` が要ります。
- 着手中のタスクをほかのマシンで書き換えても、claim したマシンのリースはそのまま残ります。
- 記憶の ID は `mm-` で始まります。キー付きの記憶は ID がキーから決まるので、どのマシンで覚えても同じ記憶になります。

気をつけること:

- 同じタスクや記憶を 2 台で変えたら、後から変えた方が残ります。同じ秒なら、どちらのマシンでも同じ方が残ります。
- claim はマシンをまたいでは排他になりません。同期する前なら、2 台が同じタスクを claim できてしまいます。同期すると片方の claim だけが残ります。
- 2 台の依存を合わせると輪になる時は、一番古いタスクの依存を 1 つ外して、警告を出します。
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
