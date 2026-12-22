# ロードマップ

OpenSubledger は、利用する会社のプライベートクラウドに置く OSS の補助元帳である。独立したサービスとして動かし、業務サービスから gRPC で会計イベントを受け付ける。業務サービスとはデータベースを分け、間にキューを置く構成を推奨する（[構成の判断](docs/adr/0010-service-boundary.md)）。ホスティングサービスとしては提供しない。

会計の不変条件を守る機能は[実装済み](docs/implemented.md)なので、次は業務サービスから確実に使えるようにする。以下は順序を示すもので、リリース日の約束ではない。完了した項目は[実装済みの機能](docs/implemented.md)へ移す。[English](docs/en/roadmap.md)

| 版 | できるようになること |
|---|---|
| v0.1 | 手元で試せる |
| v0.2 | 業務サービスから gRPC で使える |
| v0.3 | 送信漏れを見つけ、更新に追従できる |
| v0.4 | 会計ソフトに渡せる |
| v1.0 | 本番で使える |

## v0.1 — 手元で試せる

- [ ] 配布物を自動で作る（[#1](https://github.com/6igtree/opensubledger/issues/1)）。
- [ ] まっさらな環境で Compose の手順と障害復旧を確認する（[#4](https://github.com/6igtree/opensubledger/issues/4)）。
- [ ] 非公開の脆弱性報告を有効にし（[#2](https://github.com/6igtree/opensubledger/issues/2)）、製品名を確定する（[#3](https://github.com/6igtree/opensubledger/issues/3)）。
- [ ] 公開する（[#5](https://github.com/6igtree/opensubledger/issues/5)）。

## v0.2 — 業務サービスから gRPC で使える

- [ ] **gRPC サーバー（[#6](https://github.com/6igtree/opensubledger/issues/6)）。** [契約](docs/adr/0011-event-contract.md)に従い、イベントの登録、処理状態と判断、仕訳、保留、債権債務と残高の照会、締めの申請と承認を提供する。イベントの種類を登録し、受付時に検査する。CLI と同じ関数を呼び、会計判断を持たない。呼び出し元のサービスを認証し、扱える法人、発行元、操作を制限する。
- [ ] **公開前に決める API の形。** 一覧の上限とページング（[#35](https://github.com/6igtree/opensubledger/issues/35)）、エラーの対応（[#36](https://github.com/6igtree/opensubledger/issues/36)）。
- [ ] **登録と締めの性能。** 登録時の DB との往復を減らし（[#39](https://github.com/6igtree/opensubledger/issues/39)）、件数の多い月も締められるようにする（[#34](https://github.com/6igtree/opensubledger/issues/34)）。
- [ ] **確実な送信の見本（[#23](https://github.com/6igtree/opensubledger/issues/23)）。** 送信待ちの表、送信係、キュー、受信係、退避用のキューまでを `examples/` に置く。停止、重複、順序の入れ替わりを起こして検証する。
- [ ] **プライベートクラウドでの運用。** 既存の Temporal への同居（[#24](https://github.com/6igtree/opensubledger/issues/24)）、障害の原因を追えるログ（[#37](https://github.com/6igtree/opensubledger/issues/37)）、死活監視、サーバーと Worker の配置を手順にする。
- [ ] **配送管理サービスとの接続（[#25](https://github.com/6igtree/opensubledger/issues/25)）。** 会計イベントを送り、既存の計算結果と並行検算する。独立した配送の試作は整理する（[#9](https://github.com/6igtree/opensubledger/issues/9)）。

完了の条件: 別のデータベースを使う業務サービスから、OpenSubledger の停止を挟んでも漏れと重複なくイベントが届き、月次締めまで実行できる。

## v0.3 — 送信漏れを見つけ、更新に追従できる

- [ ] **[上流照合](docs/audit.md)（[#45](https://github.com/6igtree/opensubledger/issues/45)）。** 業務サービスが確定した件数・総額と取込実績を比べ、差異と解決の記録を締めに組み込む。
- [ ] **DB の移行手段（[#42](https://github.com/6igtree/opensubledger/issues/42)）。** 版の間でスキーマを更新し、確定済みの記録と過去の判断の再現性を保つ。この版から、開発用DBの作り直しを前提にしない。
- [ ] **負荷試験。** gRPC とキューの両方の経路で、並行登録のスループット、p95・p99 レイテンシ、ロック待機、月次締めと残高集計の所要時間を測る。パーティショニングは先回りして導入しない。
- [ ] **代理回収型マーケットプレイス（[#26](https://github.com/6igtree/opensubledger/issues/26)）。** 入金、支払、振込後の返品、次回精算での相殺まで通す。会計コアに業種固有の分岐を加えない。
- [ ] **1帳簿1通貨での USD と EUR**（[#7](https://github.com/6igtree/opensubledger/issues/7)）。
- [ ] **決済サービスの変換例。** Stripe の Webhook を会計イベントに変換する（[#8](https://github.com/6igtree/opensubledger/issues/8)）。

## v0.4 — 会計ソフトに渡せる

- [ ] **[仕訳の集約と出力](docs/integrations.md)。** 科目、取引先、管理会計軸のコードを変換した汎用 CSV を出力し、集約後も元の仕訳明細をたどれるようにする。
- [ ] **経理画面のための参照関数とサンプル。** [月次レビュー](docs/accountant.md)に必要な一覧と明細を API から取得できるようにする。画面は各社の管理画面に組み込む想定で、サンプルだけを提供する。

## v1.0 — 本番で使える

次をすべて満たしたときに正式リリースとする。

- [ ] API、イベント契約、方針ファイルの互換性の約束と、廃止の手順を定める。
- [ ] 締めた月の再締めを、旧版の記録を残したまま承認付きで行える。
- [ ] バックアップからの復元後に、仕訳、締め、過去の判断を検証できる。
- [ ] 呼び出し元が認証した承認者を記録し、申請者と承認者を分けられる。
- [ ] 会計の専門家が会計処理の例を、第三者が DB の権限と整合性の検査をレビューする。
- [ ] 外部の1社以上が、合成データまたは並行検算で1か月分の締めを完了する。

## その後の候補

需要と、保守に参加する人の有無で判断する。

- 会計ソフト別の Connector と転記結果の照合
- 為替換算と、1帳簿での複数通貨
- 言語別の SDK、[独自検証の外部 Hook](docs/extensions.md)

## 当面やらないこと

- ホスティングサービス、利用者管理、テナント管理
- 業務サービスに組み込む Go パッケージ。業務サービスからは gRPC を使う
- 特定のキュー製品への本体の対応。受信係の見本を提供する
- [請求書や支払通知の作成](docs/documents.md)
- 会計基準別の Rule Pack
- OpenPayment 専用の連携。決済結果は会計イベントとして受け取れる

決済の実行、料金の計算、税額の計算は、今後も外部の責務とする。

## 変えない方針

- 会計方針・ルール・評価器の版、過去の判断の再現性、確定済み記録の不変性、訂正履歴、監査証跡は、どの版でも必須とする。
- 入口によって不変条件を弱めない。API と CLI は同じ会計コアと同じ DB の検査を通る。
- PostgreSQL を記録の正本とし、Temporal は待機、承認、再試行を受け持つ。登録と仕訳は Temporal の停止中も受け付ける。
- 会計DBに接続するのは OpenSubledger だけとする。
- 業種固有の分岐をコアに加えない。会計判断は Go、不変条件は DB に置く。
- v0.3 までは後方互換性を維持せず、互換レイヤーを作らない。v1.0 までは、互換性のない変更を CHANGELOG に記す。

## 旧 Phase との対応

ADR など過去の文書にある Phase は、次のように読み替える。

| 旧区分 | 現在 |
|---|---|
| Phase 1・2 | 実装済み |
| Phase 3 | API と配送との接続は v0.2、上流照合と負荷試験は v0.3 |
| Phase 4 | 仕訳出力と画面のサンプルは v0.4、再締めと承認者の記録は v1.0、ERP Connector はその後の候補 |
| Phase 5 | USD と EUR は v0.3、それ以外はその後の候補か、当面やらないこと |

ライセンスは [Apache License 2.0](LICENSE)。製品名は商標の確認後に確定する。
