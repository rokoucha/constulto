# constulto

コーディングエージェントが別のコーディングエージェントへレビューや実装を依頼するためのツール

## How to use

```sh
# 推論を実行せず、設定・CLI版・必要な制御機能を確認
constulto doctor

# 対象と起動予定を確認（モデルは呼ばない）
constulto review --kind design --brief brief.md --dry-run

# 設計レビュー
constulto review --kind design --brief brief.md

# 同じ対象を独立した2担当でレビュー（設定のmaxConcurrencyまで並列実行）
constulto review --kind design --brief brief.md --agent claude --agent muse

# merge-baseからtracked working treeまでの実装レビュー
constulto review --kind implementation --base main --brief brief.md

# 未追跡ファイルを明示的に対象へ加える
constulto review --kind implementation --base main --brief brief.md --include path/to/new.go

# 保存済み結果を表示
constulto show <run-id>
constulto show <run-id> --json

# 同じ対象へ反証・追加資料を渡す（既定1回まで）
constulto followup <run-id> --brief rebuttal.md

# 複数担当の結果から1担当を選んで再照会
constulto followup <run-id> --agent muse --brief rebuttal.md

# 親エージェント用Skillを確認・明示的にインストール
constulto skill show
constulto skill install --agent codex --dry-run
constulto skill install --agent codex

# Claude Code用（~/.claude/skills/constulto/SKILL.md）
constulto skill install --agent claude --dry-run
constulto skill install --agent claude

# 既存Skillとの差分確認後、明示的に更新
constulto skill install --agent codex --force
```

- `review` は開始時にrun IDと保存先をstderrへ、最終結果をstdoutへ出します
  - 既定の記録先は `${XDG_STATE_HOME:-~/.local/state}/constulto/runs/` です
  - 実行中に対象が変化した結果には `stale` が付きます
- `--include` のパスはGitリポジトリのルート基準です
- `--json` はdry-runを含めてstdoutへ単一のJSON文書を出します
- `maxFollowups` は元のrunから派生する追加照会の合計上限です
  - 各followupは元の依頼書を維持し、新しい証拠を別ファイルへ保存します。

同梱Skillでは、「Claudeにこの変更をレビューして」のような送信先を指定した依頼を、レビューに必要な差分・関連ソース・README・依存定義・テストなどの送信許可として扱います。同じタスク・送信先で資料を追加するたびに、ファイル一覧やペイロードへの再承認は求めません。資格情報や無関係な機微情報などは対象外です。Codexなどの実行環境が行う承認審査を無効にするものではありません。既存のSkillには `constulto skill install --agent codex --force` で反映してください。

## 設定

- ユーザー設定: `${XDG_CONFIG_HOME:-~/.config}/constulto/config.json`
- プロジェクト設定: リポジトリ直下の `constulto.json`
  - 実行ファイルとモデルはユーザー設定だけで指定でき、プロジェクト設定からは上書きできません

```json
{
  "version": 1,
  "defaults": {
    "agent": "claude",
    "timeoutSeconds": 600,
    "maxConcurrency": 2,
    "maxFollowups": 1
  },
  "agents": {
    "claude": {
      "adapter": "claude",
      "command": "claude"
    },
    "muse": {
      "adapter": "muse",
      "command": "muse"
    },
    "codex": {
      "adapter": "codex",
      "command": "codex"
    },
    "antigravity": {
      "adapter": "antigravity",
      "command": "agy"
    },
    "cursor": {
      "adapter": "cursor",
      "command": "cursor-agent"
    },
    "open-model": {
      "adapter": "opencode",
      "command": "opencode",
      "model": "provider/model"
    }
  }
}
```

## Claude CodeやCodexから実装を委譲する

`implement` はユーザー設定のプロファイルを1つ選んで実装を委譲します。初期対応は OpenCode と Codex です。OpenCode Go の Muse Spark 1.3 Contributor を使う場合は、OpenCode CLI で OpenCode Go にログインし、`agents` に次のプロファイルを追加します。

```json
"opencode": {
  "adapter": "opencode",
  "command": "opencode",
  "model": "opencode-go/muse-spark-1.3-contributor"
}
```

対象リポジトリで、変更範囲、受け入れ条件、確認用コマンドを記した依頼書を指定します。Codex へ委譲する場合も同じコマンドで `--agent codex` を指定できます。

```sh
constulto implement --agent opencode --brief implement.md --dry-run
constulto implement --agent opencode --brief implement.md --json
git apply --check /path/from/result/changes.patch
git apply /path/from/result/changes.patch
```

- 作業コピーには追跡中ファイルの現在の内容を使います。未追跡ファイルは `--include path/to/file` で指定し、ignore とプロジェクト設定の `exclude` に該当する未追跡ファイルは対象外です。追跡中ファイルにも `exclude` が適用されます。Gitの履歴・リモート・リポジトリのローカル設定は持ち込みません。サブモジュールは未対応です。委譲先が入れ子のGitリポジトリを作った場合は失敗として報告し、その外で採取できた差分を保存します。
- 結果にはステータス、担当の報告、パッチのパスが含まれます。記録先は `${XDG_STATE_HOME:-~/.local/state}/constulto/implementations/` です。失敗時に採取できた差分は `partial.patch` に保存します。パッチが空なら `no-changes` を返します。
- 親エージェントがパッチを確認してから適用し、必要なテストを再実行します。委譲中の元ファイルの変更や、親側のローカル ignore に該当する同名ファイルとの競合は、`git apply --check` で確認してください。
- OpenCode の実装エージェントには編集とシェル実行を許可します。一時Gitリポジトリは作業の分離に使います。シェルをOSレベルで制限する必要がある場合は、呼び出し元のサンドボックスを使い、信頼できるCLIとリポジトリで実行してください。Codex は `workspace-write` で起動します。

## Claude CodeからCodexへレビューを依頼する

1. `constulto skill install --agent claude` でスキルをインストールします。既存版の更新は `--force` を指定します。
2. 上記のユーザー設定に `codex` プロファイルを追加します。主にCodexへ依頼する場合は `defaults.agent` も `codex` にします。
3. `constulto doctor --agent codex` でCLIの対応状況を確認します。
4. Claude Codeで「constultoでCodexにこの変更をレビューして」と依頼します。CLIからは `constulto review --agent codex --kind implementation --base main --brief brief.md` でも実行できます。

Codexは通常のユーザー設定（`$CODEX_HOME/config.toml`、既定は `~/.codex/config.toml`）を読み込みます。LiteLLM Proxyのprovider・接続先・認証はCodex側で設定し、通常のCodex CLIで接続できる状態にしてください。環境変数も子プロセスへ引き継ぎます。constultoの `model` を指定するとCodex側のモデルを上書きするので、Proxyのモデル名と一致させるか省略してください。

承認 `never`、ephemeral、rules無視、daemon無効は起動時に指定します。ユーザー設定のMCPやhooksなども読み込まれるため、レビューに適したCodex設定を使用してください。doctorは推論やProxyへの接続試験を行いません。

### Codexの作業ディレクトリ

Codexのレビュアーは、仮説をファイル変更やテスト実行で確かめられます。

- HEADを `git clone --shared` した一時ディレクトリに、追跡中ファイルの未commitの変更と `--include` したファイルを再現し、そこを作業ディレクトリとして `--sandbox workspace-write` で起動します。ignoredファイルと `--include` していない未追跡ファイルは複製しません
- 書き込めるのはクローンと `$TMPDIR`・`/tmp` だけで、元のリポジトリへの書き込みはCodexのsandboxで防ぎます（リポジトリ自体が一時ディレクトリ配下にある場合は防げません）。ネットワークとサブエージェントは `config.toml` の設定にかかわらず無効にします。クローンの準備ではユーザーのGitフックを実行しません
- レビュアーが加えた変更は記録先の `workspace.patch` に保存し、一時ディレクトリは実行後に削除します。差分が4MiBを超える場合は変更ファイルの一覧だけを保存します

## doctor

設定した全プロファイル（`--agent`指定時は選択したもの）のCLI版と必要な制御フラグ、およびCodex・Claude Codeのインストール済みSkillが同梱版と一致するかを確認します。
実行結果にはツール・テンプレート・アダプターの版、実際に観測できたモデル、適用した制限、provider報告コストを保存します。
provider報告コストは実際の請求額を保証しません。

Cursor CLI は `--mode ask` と `--sandbox enabled` で実行し、一時設定で Shell・Write・WebFetch・MCP とサブエージェント起動を拒否します。読み取れる範囲は Cursor の実行環境に依存します。
Cursor 用のアダプターには `cursor-agent` を指定します。Grok Build に移行済みの `grok` は別のCLI契約を使います。

OpenCode は 1.18.x・1.19.x と 2.4.x に対応します。2.4.x は `--standalone` で専用サーバーを起動し、1.x は `--pure` で起動します。どちらもリポジトリ設定を無効にし、レビューでは一時設定の読み取り専用エージェントを使います。OpenCode の認証と `model` に指定するモデルは利用環境で設定してください。

## License

Copyright (c) 2026 Rokoucha

Released under the MIT license, see LICENSE.
