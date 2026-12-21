# remote-ffmpeg

EPGStationのH.265エンコードを、Oracle Cloud Infrastructure（OCI）のプリエンプティブ・インスタンスへ逃がすための個人用ツールです。

録画終了後、EPGStationから呼ばれたスクリプトがTSファイルとジョブ定義をOCI Object Storageへ上げ、ワーカー用インスタンスを都度作成します。インスタンス側でffmpegを実行し、結果をObject Storage経由で戻したら、インスタンスと一時オブジェクトを削除します。

プリエンプティブ・インスタンスが途中で破棄された場合や、OCI側で失敗した場合は、同じffmpeg引数でローカルエンコードへフォールバックします。

## 構成

```text
EPGStation
  |
  | enc265remote.js
  v
remote-enc (Go)
  |-- TS / job.json を Object Storage へアップロード
  |-- プリエンプティブ・インスタンスを作成
  |-- SSHで進捗と終了コードを監視
  |-- 結果をダウンロード
  `-- インスタンスと一時オブジェクトを削除

OCIワーカー
  |-- ffmpeg-job.service
  |-- ffmpeg-job-start.sh
  `-- ffmpeg-workerコンテナ
        |-- rcloneで入力を取得
        |-- ffmpegでH.265エンコード
        `-- rcloneで結果をアップロード
```

## ファイル

| ファイル | 役割 |
|---|---|
| `enc265remote.js` | EPGStationから呼ばれ、ffmpeg引数とjob.jsonを作って`remote-enc`を起動する |
| `orchestrator/` | Go製オーケストレータ`remote-enc` |
| `orchestrator/config.example.json` | `remote-enc`設定例 |
| `Dockerfile` | ffmpegとrcloneを含むワーカーコンテナ |
| `runner.sh` | ワーカーコンテナ内で入力取得、ffmpeg実行、結果アップロードを行う |
| `ffmpeg-job.service` | ワーカーVM起動時にジョブを開始するsystemdユニット |
| `ffmpeg-job-start.sh` | インスタンスメタデータを読み、ワーカーコンテナを起動する |

## 前提

このツールは、作者の自宅環境向けに作ったものです。利用するには、少なくとも次の準備が必要です。

- OCIアカウント
- Object Storageバケット
- OCIRへpushしたワーカーコンテナイメージ
- Ubuntu、Docker、sshd、`ffmpeg-job.service`、`ffmpeg-job-start.sh`を含むカスタムイメージ
- ワーカーVMからOCIRをpullするためのInstance Principal認証
- ワーカーVMからObject Storageへアクセスするための動的グループとポリシー
- `remote-enc`を実行する側から、ワーカーVMのプライベートIPへSSH接続できるネットワーク経路
- `remote-enc`用のOCI APIキーとSSH鍵ペア
- EPGStation側でARIB字幕を扱えるffmpeg

`remote-enc`はワーカーVMへ公開IPを割り当てず、プライベートIPへSSH接続します。自宅LANとOCI VCNの間にVPNなどの経路を用意してください。

## OCI側の準備

名前やOCIDは、自分の環境に合わせて読み替えてください。

### 1. Object Storageバケット

ジョブ用バケットを作成します。設定例では`ffmpeg-jobs`という名前を使っています。

失敗時に残ったオブジェクトを掃除するため、数日で削除するライフサイクルルールと、未完了マルチパートアップロードを中止するルールを付けることを推奨します。

### 2. ワーカーイメージ

OCIRへログインしてから、ワーカーイメージをbuildしてpushします。

```sh
docker login kix.ocir.io

docker buildx build --platform linux/amd64,linux/arm64 \
  -t kix.ocir.io/<namespace>/ffmpeg-worker:latest \
  --push .
```

DockerfileはBtbNの静的ffmpegビルドを取得します。`latest`を使うため、再ビルドでffmpegのバージョンが変わる可能性があります。ビルド時の`ffmpeg -version`を記録しておいてください。

rcloneはDockerfile内の`RCLONE_VERSION`で固定しています。

### 3. 動的グループとポリシー

ワーカーVMがInstance PrincipalでOCIRとObject Storageへアクセスできるようにします。

作者の環境では、動的グループのマッチングにコンパートメントを使っています。専用コンパートメントを用意した方が、権限の範囲を絞れます。

```text
ALL {instance.compartment.id = '<compartment-ocid>'}
```

ポリシーの例です。

```text
Allow dynamic-group <dynamic-group> to read repos in compartment <compartment>
Allow dynamic-group <dynamic-group> to manage objects in compartment <compartment> where target.bucket.name='<bucket>'
Allow dynamic-group <dynamic-group> to read buckets in compartment <compartment> where target.bucket.name='<bucket>'
```

`remote-enc`を実行するIAMユーザーまたはグループには、少なくとも次の権限が必要です。

```text
Allow group <group> to manage instance-family in compartment <compartment>
Allow group <group> to use virtual-network-family in compartment <compartment>
Allow group <group> to manage objects in compartment <compartment> where target.bucket.name='<bucket>'
Allow group <group> to read buckets in compartment <compartment> where target.bucket.name='<bucket>'
```

実際のポリシーは、OCIの現在の仕様と自分のコンパートメント構成に合わせて確認してください。

### 4. ワーカーVMのカスタムイメージ

Ubuntuインスタンスを用意し、次を入れてカスタムイメージ化します。

- Docker Engine
- sshd
- Instance PrincipalでOCIRをpullできるDocker credential helper
- `ffmpeg-job.service`
- `ffmpeg-job-start.sh`
- 必要に応じて、pull失敗時のフォールバック用ワーカーイメージ

`ffmpeg-job-start.sh`は`/usr/local/bin/ffmpeg-job-start.sh`へ置き、実行権限を付けます。

```sh
sudo install -m 0755 ffmpeg-job-start.sh /usr/local/bin/ffmpeg-job-start.sh
sudo install -m 0644 ffmpeg-job.service /etc/systemd/system/ffmpeg-job.service
sudo systemctl daemon-reload
sudo systemctl enable docker ffmpeg-job.service
```

カスタムイメージへ、個人のOCI APIキー、Auth Token、SSH秘密鍵を残さないでください。ワーカー側の認証はInstance Principalで行います。

## remote-encのビルド

Goが必要です。

```sh
cd orchestrator
CGO_ENABLED=0 go build -o remote-enc .
```

EPGStationコンテナへ入れる場合は、生成した`remote-enc`をイメージへコピーしてください。

## 設定

`orchestrator/config.example.json`をコピーし、自分の環境に合わせて編集します。

主な設定項目は次の通りです。

| 項目 | 内容 |
|---|---|
| `region` | OCIリージョン |
| `compartment_id` | コンパートメントOCID |
| `subnet_id` | ワーカーVMを置くサブネットOCID |
| `availability_domain` | Availability Domain |
| `image_id` | ワーカーVMのカスタムイメージOCID |
| `shape` | インスタンスシェイプ |
| `ocpus` / `memory_gb` | OCPU数とメモリ |
| `bucket` / `namespace` | Object Storageバケットとテナンシネームスペース |
| `worker_image` | OCIRのワーカーイメージ |
| `ssh_user` / `ssh_key_path` | ワーカーVMへのSSHユーザーと秘密鍵 |
| `local_ffmpeg` | フォールバック用ffmpeg |
| `oci_config_path` / `oci_profile` | OCI設定ファイルとプロファイル |
| `boot_volume_gb` / `boot_volume_max_gb` | ワーカーVMのルートボリューム下限と上限（GB）。入力が大きい場合は入力×1.3＋10GBまで自動で広がり、上限を超える場合は起動せずローカルへフォールバック |
| `log_file` | `remote-enc`のログ追記先。EPGStationは子のstderrを残さないため、失敗時の証跡はここに残る（既定`/app/logs/remote-enc.log`） |

設定ファイルへOCI APIキーの秘密鍵そのものは書きません。OCI設定ファイルと鍵ファイルは、EPGStation側の安全な場所へ置いてください。

作者の環境では、既定シェイプとして`VM.Standard.E6.Flex`の8 OCPU / 8GBを使っています。料金と性能は時期やリージョンで変わるため、使う前に確認してください。

## 動作確認

OCI認証と参照先を確認します。

```sh
./remote-enc -config config.json -check-oci
```

ジョブ定義と入力ファイルを用意すれば、計画だけを表示できます。

```sh
INPUT=input.ts OUTPUT=output.mp4 \
  ./remote-enc -config config.json -job job.json -dry-run
```

出力のダウンロードは50MiBのRangeチャンク単位で行い、チャンクごとに再試行します。最終的に失敗した場合は、完成した出力オブジェクトをバケットに残すので、手動で回収できます（バケットのライフサイクル削除が前提）。

ダウンロードだけを試す場合は`-download-object`を使います。

```sh
./remote-enc -config config.json -download-object <object> -output <path>
```

ローカルだけで実行する場合は`-local-only`を使います。

```sh
INPUT=input.ts OUTPUT=output.mp4 \
  ./remote-enc -config config.json -job job.json -local-only
```

## EPGStationへの組み込み

`enc265remote.js`をEPGStationのconfigディレクトリへ置き、エンコード設定から呼びます。

```yaml
encode:
  - name: H.265-remote
    cmd: '%NODE% %ROOT%/config/enc265remote.js'
  - name: H.265-remote-HQ
    cmd: '%NODE% %ROOT%/config/enc265remote.js crf=26 preset=slow'
  - name: H.265-remote-Low
    cmd: '%NODE% %ROOT%/config/enc265remote.js crf=36 preset=fast height=720'
```

既定の配置は次の通りです。

- `remote-enc`: `/usr/local/bin/remote-enc`
- 設定ファイル: `/app/config/remote-enc/config.json`

変更する場合は、環境変数`REMOTE_ENC_BIN`と`REMOTE_ENC_CONFIG`で指定できます。

`enc265remote.js`は、インターレース解除、アスペクト比修正、ARIB字幕の`mov_text`化、二重音声の主音声・副音声分離を行います。

フォールバック用ffmpegでもARIB字幕を扱える必要があります。作者の環境では、ワーカーと同じBtbN静的ffmpegをEPGStationイメージへ入れ、`local_ffmpeg`で指定しています。

## 注意

- プリエンプティブ・インスタンスは途中で破棄される可能性があります。
- ワーカーVMのホスト鍵は起動ごとに変わるため、`remote-enc`はSSHホスト鍵検証を無効化しています。プライベートネットワーク内での利用を前提にしています。
- 同時エンコード数は、EPGStation側の設定で制限してください。
- OCIの料金、シェイプの可用性、プリエンプティブ・インスタンスの条件は変わる可能性があります。
- 録画ファイルをObject Storageへアップロードします。利用する放送や契約の条件を確認してください。

## ライセンス

MIT Licenseです。詳細は`LICENSE`を見てください。

ワーカーイメージに含まれるffmpegやrcloneなど、外部ソフトウェアのライセンスは、それぞれの配布元の条件に従います。
