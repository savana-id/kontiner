# Desain Kontiner

**Status** — Design document: the architecture and the reasons behind it. Implementation status per feature is in [tasks.md](tasks.md); how to use what is available is in the [documentation](#documentation).

Kontiner menjalankan aplikasi dalam container Linux, memindahkan workload beserta volume antar-worker, dan memberikan alamat layanan yang stabil. Target awalnya adalah satu master, dua worker Linux, satu Traefik sebagai ingress, dan satu operator atau tim yang saling dipercaya. Pemindahan workload stateful dilakukan dengan menghentikan instance sumber dan membuat instance baru di tujuan. Data di volume bernama ikut pindah.

Bocker menjadi referensi untuk pola cgroup, namespace, bridge/veth, dan snapshot Btrfs. Kontiner menggunakan cgroup v2, bundle OCI, dan `runc` sebagai runtime. [Bocker](https://github.com/p8952/bocker/blob/master/bocker) · [Linux cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html) · [runc](https://github.com/opencontainers/runc)

## Documentation

This page is also the entry point to the documentation. The operator guide is in [`docs/`](docs/README.md).

![Kontiner architecture: the control plane on the master host, Node 1 master-worker-node with Traefik and monitoring, Node 2 for applications](docs/images/architecture.svg)

**Getting started**

- [README](README.md): features, architecture, and the [quick start](README.md#quick-start) (master, worker, CLI).
- [Operator guide](docs/README.md): the full table of contents of `docs/`.
- [Concepts](docs/concepts.md): the object model: Box, Workload, Revision, Instance, Volume, Service, Ingress, and Operation.

**Installing and running a cluster**

- [Master setup](docs/setup-master.md): the installer, options, the system worker, identities, enrollment tokens, backup and restore.
- [Worker setup](docs/setup-worker.md): host prerequisites, the installer, and enrollment.
- [Install from source](docs/install-from-source.md): build `kt`, then install the master, workers, and CLI by hand.
- [Rolling upgrades](docs/upgrade.md): master/worker version rules, upgrade order, and rollback.
- [Certificates and rotation](docs/certificates.md): worker identities, automatic renewal, the API, the CA, and public TLS.

**Deploying applications**

- [Deploying a Box](docs/deploy-box.md): manifests, apply, status, logs, `kt exec`, CronJobs, Configs, Secrets, rollback, and delete.
- [Images from a private registry](docs/private-registry.md): `imagePullSecrets`, node credentials, and ghcr.io from CI.
- [Deploy from GitHub Actions](README.md#deploy-from-github-actions): deployer identities and the workflow.

**Networking**

- [Networking and Services](docs/networking.md): instance IPs, internal DNS, Box isolation, shared Services, NodePorts, Ingress, and TLS.
- [Network internals](docs/network-internals.md): the Linux commands underneath (`ip`, network namespaces, veth, routes, IP-in-IP, nftables), and a comparison with Kubernetes.

**Observability and testing**

- [Observability](docs/observability.md): logs (Loki), metrics (Prometheus), and the built-in Grafana dashboards. Extra dashboards are in [`docs/grafana/`](docs/grafana/README.md).
- [Lab failure tests](docs/testing.md): load balancing, a lost worker, disk pressure, and a lost control plane.
- [Lab deployment](docs/lab.md): the topology and the steps to build a lab cluster.

**Development and extensions**

- [Go SDK](docs/sdk.md): the public Go client.
- [Plugin kinds](docs/plugin-kinds.md) and the [plugin list](plugins/README.md): kinds added by plugins, such as the Vault External Secret Operator.
- [Task list](tasks.md): feature status and acceptance criteria.
- [Kontiner.pdf](docs/Kontiner.pdf): an introduction deck for infrastructure providers.

## Control plane dan data plane

![Kontiner control plane and data plane: you or CI use the kt CLI or GitHub Action against the API server (HTTPS with mTLS). The control plane on the master host holds etcd, the controllers (rollout, cron, repair, autoscale, volume move), the scheduler, and the versioned Ingress routes for Traefik. The data plane has master-worker-node with the system Boxes (monitoring, the Vault External Secret Operator, Traefik) and workers A and B with application Boxes. Every agent receives assignments and reports status over mTLS, runs instances with runc on Btrfs, and pulls images from an OCI registry. End users reach applications through Traefik over HTTPS. Volumes move between workers by stopping the instance, sending the Btrfs snapshot, and starting it on the destination. The operator reads secrets from an optional Vault (KV v2).](docs/images/design-architecture.svg)

| Komponen | Tanggung jawab |
| --- | --- |
| Master | Autentikasi, validasi manifest, penjadwalan, rekonsiliasi, autoscaling, koordinasi operasi, dan publikasi konfigurasi rute. |
| etcd | Menyimpan desired state, revisi, penempatan, kepemilikan volume, status operasi, dan versi rute. Observasi yang berubah cepat diringkas agar tidak membebani etcd. |
| Worker | Menjalankan runtime, mengatur cgroup dan jaringan, menarik image, memasang volume, menjalankan init, dan melaporkan status, metrik, serta endpoint. |
| Worker ingress | Menjalankan Traefik yang membaca rute dan TLS dari master dan meneruskan trafik langsung ke instance. Secara default perannya ada di `master-worker-node`. |
| External Secret Operator Vault | Plugin opsional yang berjalan sebagai Box sistem. Membaca Vault KV v2 dan menyinkronkan Secret melalui API Kontiner. |
| Registry, penyimpanan backup, dan stack observability | Layanan infrastruktur dengan data dan prosedur startup mandiri agar cluster dapat dipulihkan dari kondisi kosong. Prometheus menyimpan metrik, Grafana Loki menyimpan log, dan Grafana menyajikan dashboard bawaan, masing-masing dengan retensi mandiri. |

Dependensi fondasi — etcd, API master, dan registry — dirancang sebagai container bootstrap yang dikelola langsung oleh agent dari image cache lokal sebelum control plane tersedia, memakai volume Btrfs bernama untuk datanya. Setelah control plane berjalan, Prometheus, Loki, Grafana, dan Traefik ingress berjalan sebagai Box Kontiner. Vault opsional dan dapat berjalan sebagai container di jaringan privat atau sebagai layanan Vault yang sudah tersedia di luar cluster. Setiap layanan stateful menyimpan data pada volume dan mengikuti prosedur backup serta pemulihannya sendiri.

Worker membuka koneksi mTLS ke API untuk membaca assignment, mengambil Secret untuk assignment aktif, dan mengirim status miliknya. Assignment membawa ID workload dan instance, revisi, generasi penempatan, image digest, resource, dan referensi volume serta Secret Kontiner. Controller hanya menerima status jika identitas worker, ID instance, dan generasi sama persis dengan assignment aktif. Validasi ulang saat penyimpanan status agar perubahan assignment dan laporan worker tidak saling mendahului. Gunakan transaksi compare-and-swap etcd untuk mutasi yang berkonflik, dan simpan kemajuan operasi sebelum berpindah fase. Setelah koneksi terputus, worker mengambil snapshot assignment terbaru lalu kembali mengikuti perubahan. [API etcd](https://etcd.io/docs/v3.6/learning/api/)

Scheduler mempertimbangkan resource request, arsitektur CPU, label, status drain, ruang disk, dan lokasi volume. Setelah memfilter node yang memenuhi syarat, utamakan node dengan replika workload paling sedikit, lalu sisa CPU terbanyak. Gunakan ID node sebagai pembanding terakhir agar hasil stabil. Worker yang tidak memenuhi prasyarat tetap terlihat dengan alasan penolakan. `node cordon` menghentikan placement baru. `node drain` memindahkan workload stateless dan menampilkan volume stateful yang masih memerlukan operasi move.

## Model objek dan lifecycle

| Objek | Identitas dan kegunaan |
| --- | --- |
| Tenant | Pemilik satu atau lebih Box dan batas utama otorisasi, kuota, serta isolasi. |
| Box | Bundle deployment bernama dengan ID stabil dan satu tenant pemilik. Bundle mengelompokkan Volume, Workload, Service, Ingress, dan ExternalSecret sebagai satu unit apply, rollback, dan delete. |
| Workload | Nama dan ID stabil, jumlah replika, strategi rollout, referensi volume, serta konfigurasi scaling. |
| Revision | Snapshot konfigurasi deployment, termasuk image digest dan profil init yang telah di-resolve. |
| Instance | Satu eksekusi workload dengan ID unik, worker, generasi, root filesystem, namespace, cgroup, dan endpoint. |
| Volume | Data persisten dengan ID, node pemilik, generasi kepemilikan, status attachment, dan riwayat backup. |
| Service | Nama privat stabil dan kumpulan endpoint instance yang ready. |
| Ingress | Hostname, path HTTP, sertifikat TLS, dan Service tujuan. |
| Operation | ID, fase, target, hasil, dan alasan gagal untuk operasi asinkron. |

- **Apply dan rollback.** Apply menyimpan revisi yang diinginkan. Rollback menjalankan revisi sebelumnya dengan data volume saat ini. Untuk stateless, gunakan maksimal satu instance tambahan per rollout dan tunggu readiness sebelum menghentikan instance lama. Untuk single-writer, hentikan instance lama sebelum membuat penggantinya.
- **Restart.** Keluarkan endpoint dari Traefik dan lakukan drain. Hentikan proses, konfirmasi cgroup kosong, lepas mount, lalu hapus instance. Buat instance dengan ID baru dari revisi yang sama, pasang kembali volume dan Secret Kontiner, jalankan init, lalu publikasikan endpoint ketika ready.
- **Stop dan start.** Stop menyimpan desired state berhenti dan menghapus instance. Start membangun instance baru dari spec yang tersimpan.
- **Delete.** Hapus workload dan rute. Volume memiliki siklus hidup sendiri dan penghapusannya menggunakan perintah eksplisit.
- **Box.** Apply box membuat revisi box yang mencatat anggota dan revisi tiap objek, lalu menjalankan rollout dalam urutan Volume, Workload, Service, Ingress dan menunggu readiness anggota sebelum lanjut. Rollback box mengembalikan seluruh anggota ke revisi box sebelumnya sebagai satu operasi, mengikuti aturan rollout per objek. Delete box menghapus Workload, Service, dan Ingress anggota, sedangkan Volume tetap mengikuti siklus hidupnya sendiri dan dilepas dari box tanpa terhapus. Setiap objek tetap dapat dilihat dan dipantau sendiri, tetapi box menjadi satuan apply; mutasi langsung pada anggota milik box ditolak kecuali melalui apply atau rollback box agar revisi box dan revisi anggota tetap selaras.
- **Probe.** Startup probe memberi waktu untuk inisialisasi. Readiness mengatur keikutsertaan dalam Service. Liveness yang gagal berulang memicu penggantian instance dengan backoff. Daftar workload membedakan replika desired, running, dan ready.

## Runtime, image hub, dan batas akses

Worker Linux memakai systemd dan cgroup v2 dengan subtree yang didelegasikan. Agent mengatur PID, mount, UTS, IPC, serta network namespace, resource limit (CPU, RAM, PIDs), dan perangkat. Terapkan user namespace dengan rentang UID/GID yang konsisten antar-worker untuk volume yang dapat dipindah. Jika worker tujuan tidak mendukung pemetaan yang sama, tolak move saat preflight.

Default workload memakai user non-root, seluruh capability lepas secara default, seccomp, dan `no_new_privs`. Aplikasi umumnya memakai port internal 1024 ke atas. Workload dapat meminta `CAP_NET_BIND_SERVICE` secara eksplisit bila diperlukan dan diizinkan oleh policy. Host mount, socket runtime, dan container privileged berada di luar API awal. Root filesystem dapat ditulis secara sementara, dengan opsi read-only untuk aplikasi yang mendukungnya. Simpan stdout/stderr dengan batas ukuran dan retensi. Pisahkan peran operator baca, deploy, dan admin. Audit deploy, exec, rotasi kredensial, restore, serta perubahan kepemilikan volume. Worker membuat private key lokal dan mengirim CSR. Sebelum mengirim token, worker memverifikasi server terhadap CA atau fingerprint yang diberikan operator. Master memverifikasi tanda tangan CSR dan identitas node sebelum memakai token sekali pakai secara atomik. Server mTLS mencocokkan sertifikat client dengan registrasi worker aktif untuk otorisasi. Jika registrasi berhasil tetapi respons hilang, sediakan retry untuk identitas dan CSR yang sama atau jalur pemulihan admin. Simpan hash token acak dan siapkan rotasi sertifikat sebelum kedaluwarsa. Usulan default MVP adalah TTL token satu jam dengan override eksplisit hingga 24 jam.

Gunakan CNCF Distribution melalui HTTPS sebagai image hub privat. CI mendapat hak push dan worker mendapat hak pull. Resolve tag ke digest saat apply, cek platform dan digest saat pull, dan buat cache rootfs per digest. Runtime memakai tooling OCI yang menangani layer dan whiteout. Lindungi digest yang masih diperlukan oleh rollout atau rollback dari garbage collection. [CNCF Distribution](https://distribution.github.io/distribution/)

## Storage, move, dan pemulihan

Gunakan subvolume Btrfs untuk setiap volume bernama. Buat rootfs sementara dari image cache. Data aplikasi yang harus bertahan setelah restart berada di volume bernama. Setiap volume memiliki satu pemilik dan paling banyak satu attachment writable, termasuk pada worker standalone. Agent mencatat reservasi attachment secara atomik sebelum mount, merekonsiliasinya setelah restart, dan melepasnya setelah proses berhenti serta unmount terkonfirmasi. Move menahan reservasi yang mencegah attachment baru di sumber dan tujuan selama handoff. Volume yang dipakai satu workload berpindah sebagai satu operasi.

1. **Prepare.** Validasi kapasitas, ruang staging, pemetaan UID/GID, dan kompatibilitas worker. Pull digest yang sama dan kirim snapshot baseline read-only sambil sumber masih berjalan.
2. **Quiesce.** Tarik endpoint sumber, tunggu drain dengan batas waktu, lalu hentikan aplikasi. Pastikan proses berhenti dan semua volume dilepas. Kirim snapshot final, secara incremental bila baseline cocok.
3. **Commit.** Setelah receiver sukses dan seluruh snapshot final terverifikasi, commit semua generasi kepemilikan volume dan penempatan dalam satu transaksi. Tujuan meminta otorisasi generasi terbaru sebelum mounting.
4. **Activate.** Buat snapshot writable di tujuan, mount volume dan Secret Kontiner, lalu jalankan init. Rute kembali tersedia setelah readiness.
5. **Cleanup.** Terapkan retensi pada snapshot sumber. Bersihkan transfer parsial dan artefak staging berdasarkan ID operasi.

Sebelum commit, abort yang terverifikasi boleh mengaktifkan sumber kembali. Sesudah commit, pemulihan mengacu pada tujuan sebagai pemilik. Move balik memerlukan transfer data terbaru dari tujuan. Jika respons commit hilang atau timeout, baca ulang kepemilikan secara konsisten dan tunda penghapusan data sumber maupun hasil staging hingga hasil commit diketahui. Kedua worker memeriksa owner dan generasi sebelum mount writable.

Timeout heartbeat menandai node tidak terjangkau dan dapat memicu cordon. Epoch fencing menolak aksi lama ke API. Untuk takeover volume lokal, control plane juga membutuhkan bukti bahwa proses berhenti dan volume dilepas, atau bukti power/storage fencing. Catat bukti bersama ID instance, volume, dan epoch. Saat unfence, validasi bukti dan pertahankan cordon sampai worker selesai merekonsiliasi instance lama. [Btrfs send/receive](https://btrfs.readthedocs.io/en/latest/Send-receive.html)

**Backup dan restore.** Simpan backup volume di luar worker, dengan waktu snapshot, checksum, retensi, dan status verifikasi. Database dapat memakai backup native atau hook quiesce. Restore ke ID volume baru dan verifikasi sebelum promosi. Backup etcd, Vault, dan registry mengikuti jadwal terpisah. Lakukan restore control plane secara offline. Terbitkan epoch control plane baru agar lease, assignment, dan operasi CAS dari sebelum restore ditolak, lalu rekonsiliasi kepemilikan aktual sebelum mengizinkan penempatan baru. Target kehilangan data (RPO) dan waktu pulih (RTO) ditentukan per deployment. [Pemulihan etcd](https://etcd.io/docs/v3.6/op-guide/recovery/)

## Service, jaringan, dan load balancer

Setiap worker menjalankan bridge lokal dan veth untuk tiap instance. Worker menyediakan port backend pada IP privat. Agent mengalokasikan port secara unik per node dan menyimpan reservasinya sampai rute lama ditarik. Firewall membatasi backend ke ingress dan jaringan internal yang diizinkan. Sediakan DNS privat yang mengarahkan nama Service ke alamat ingress privat. Gunakan segmentasi jaringan host untuk deployment awal.

- **Service** mengarahkan `notes.svc.kontiner.internal:8080` ke replika ready. Traefik melakukan round-robin ke IP internal instance pada `targetPort`.
- **Ingress** memetakan `https://notes.lab.example/` ke Service dan menangani TLS. `tlsRef` menunjuk Secret Kontiner milik Box yang berisi sertifikat dan kunci. Jika sumbernya Vault, External Secret Operator menyinkronkan pasangan itu. Agent ingress membaca Secret, memvalidasi pasangan sebelum reload, dan memantau masa berlaku sertifikat.
- **Publikasi endpoint.** Endpoint masuk ke backend ketika ready dan generasinya cocok dengan assignment aktif instance tersebut. Replika yang masih memiliki assignment sah tetap melayani selama rollout. Jika Service tanpa backend ready, Traefik mengembalikan HTTP 503. Normalisasi hostname, tolak konflik hostname/path dan TLSRef per hostname, serta validasi format host, path, nama Service, dan alamat backend sebelum membuat konfigurasi.
- **Pembaruan Traefik.** Satu Traefik (`kt setup traefik`, Box sistem `traefik` di `master-worker-node`) melayani semua Ingress. Traefik membaca rute dari master lewat provider HTTP (`GET /api/v1/ingress/traefik`, mTLS dengan identitas peran `ingress`), sehingga perubahan rute dan sertifikat berlaku tanpa reload proses. Agent di worker Traefik membaca generasi yang aktif dari API Traefik lalu mengakuinya ke master; rollout Ingress menunggu pengakuan itu. Firewall worker mengizinkan instance Traefik menjangkau backend Ingress, dan hanya port backend itu. Port host 80/443 dibuka di worker yang menjalankan Traefik dan diteruskan dengan PROXY protocol. [Traefik HTTP provider](https://doc.traefik.io/traefik/providers/http/)
- **HA ingress.** Awali dengan satu Traefik. Untuk dua Traefik, keduanya membaca rute yang sama dari master, dan floating IP atau load balancer eksternal memilih yang sehat dan telah menerapkan konfigurasi yang dibutuhkan. Versi awal mendukung HTTP(S).

## Multi-tenant

Satu tenant dapat memiliki beberapa Box. Nama Box unik di dalam tenant, sehingga `tim-a/notes` dan `tim-b/notes` dapat berjalan bersamaan. API menentukan tenant dari identitas pemanggil dan memeriksa peran untuk setiap resource. CLI memakai tenant aktif pada context atau pilihan eksplisit. Identitas worker tetap dibatasi ke assignment aktif. Gunakan ID tenant dan Box pada penyimpanan resource, operasi dan idempotency key, discovery, log, serta Secret agar nama yang sama tidak berbenturan.

- **Akses dan jaringan.** Terapkan deny-by-default antar-tenant pada API, DNS, jaringan workload, serta akses volume dan backup. Akses sesama tenant antar-Box memerlukan kebijakan eksplisit. Uji juga konflik hostname Ingress dan port publik yang dialokasikan bersama.
- **Kapasitas.** Terapkan kuota CPU, memori, storage, jumlah instance, dan operasi per tenant saat admission atau penempatan. Pastikan rollout paralel tidak dapat melewati kuota.
- **Vault.** Satu server Vault dapat melayani banyak tenant dan Box. Setiap Box tetap punya identitas plugin sendiri. Pada cluster multi-tenant, path relatif `ExternalSecret.spec.vaultPath` berada di bawah `kontiner/TENANT/BOX/` dan role Vault hanya boleh membaca prefix itu. Cluster lama dapat tetap memakai prefix `kontiner/BOX/` dalam mode single-tenant. Migrasikan path dan policy secara eksplisit sebelum mengaktifkan multi-tenant agar Secret lama tidak terbaca dari tenant lain.

Target awal mendukung tenant yang berbagi cluster dan tunduk pada kebijakan operator yang sama. Tenant yang menjalankan kode yang saling tidak dipercaya memerlukan isolasi runtime dan host yang divalidasi terpisah, misalnya worker khusus atau VM.

## Secret, Vault, dan inisialisasi ala Incus

**Secret bawaan.** Konfigurasi biasa berada di revisi workload. `secrets[].ref` dan `tlsRef` merujuk nama Secret dalam Box yang sama. Secret store mengenkripsi nilai di luar revisi Box. API operator mengembalikan metadata. Worker mendapat nilai lewat jalur pengiriman terautentikasi yang memeriksa assignment aktif dan generasinya. Worker menyiapkan tmpfs khusus instance, mengatur UID/GID dan mode file `0400`, serta memasangnya read-only ke workload. Versi baru menggantikan file secara atomik tanpa restart. Jika Secret wajib belum tersedia, tahan startup dan laporkan alasan sampai tenggat rollout. Jauhkan nilai dari event, log, bundle OCI, manifest, dan cloud-init seed.

**External Secret Operator Vault.** Kode controller berada di `plugins/external-secret-operator-vault/main.go`, dibangun sebagai executable dan image OCI terpisah. Plugin berjalan sebagai Box sistem dan memakai API/SDK publik. Core menyediakan Secret store, `apiAccess`, pengiriman Secret ke worker, dan installer deklaratif. `kt setup monitoring` tetap bawaan, termasuk provisioning Box observability dan pengumpulan log oleh worker. Monitoring dapat berjalan tanpa plugin Vault.

**Kind plugin.** Plugin juga dapat mendaftarkan kind sendiri (mirip CRD). Objek kind tersebut menjadi anggota Box, divalidasi dengan JSON Schema saat apply, dan dihapus bersama Box. Plugin seperti ini terdiri dari hingga dua bagian yang dideklarasikan di descriptor: operator pusat (`operator`, satu Box `plugin-NAME`, melihat objek di semua Box) dan agent per Box (`boxAgent`, satu workload `NAME-agent` yang ditambahkan master ke setiap Box yang memiliki objek kind plugin, lalu dihapus saat objek terakhir hilang). Agent berjalan di dalam jaringan dan isolasi Box tersebut dan hanya dapat membaca serta melaporkan status objek Box-nya sendiri. Perubahan objek dikirim ke plugin melalui long poll yang langsung kembali saat ada perubahan. [Plugin kinds](docs/plugin-kinds.md)

### Provisioning per Box

1. Siapkan descriptor tepercaya yang menunjuk image plugin dengan digest, mount Vault KV v2, dan nama Box tujuan. Jalankan setup dengan `--print` untuk melihat identitas Box plugin yang akan dipasang.
2. Buat role cert di Vault yang mengizinkan identitas tersebut membaca `kv/data/kontiner/notes/*`. Pakai `--vault-ca` bila Vault menggunakan CA privat dan `--api-url` bila instance perlu alamat master yang berbeda dari context CLI.
3. Jalankan setup dan apply manifest Box. Simpan `ExternalSecret` bersama workload yang memakainya. Setup hanya perlu diulang jika konfigurasi koneksi atau versi plugin berubah.

```sh
kt setup external-secret-operator-vault --box notes --vault-addr https://vault.internal:8200 --vault-mount kv
```

Installer memvalidasi descriptor rilis dan kompatibilitas API, memakai image yang dipin dengan digest, lalu melakukan apply dan wait. Pengulangan konfigurasi yang sama idempoten. Upgrade mengganti versi plugin melalui revisi Box tanpa rebuild `kt`, master, atau worker. Satu konfigurasi dan identitas plugin berlaku untuk seluruh Box tujuan. Server Vault yang sama bisa dipakai oleh banyak Box. Role cert Vault mengikat identitas plugin dan memberi akses baca hanya pada `MOUNT/data/kontiner/BOX/*`. Token Vault berumur pendek disimpan di memori plugin. [Vault cert auth](https://developer.hashicorp.com/vault/api-docs/auth/cert) · [API Vault KV v2](https://developer.hashicorp.com/vault/api-docs/secret/kv/kv-v2)

Setiap `ExternalSecret` terdaftar sebagai anggota Box. Nama objek menentukan nama Secret yang dihasilkan. Plugin membaca deklarasi itu lewat API Kontiner dan mengambil seluruh key/value string dari path Vault. `spec.vaultPath` opsional dan relatif terhadap `kontiner/BOX/`. Jika kosong, gunakan nama objek. Tolak path absolut dan segmen traversal. Installer hanya menyimpan koneksi Vault dan identitas plugin per Box. Deklarasi sumber ada di manifest Box.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata:
  name: app-config
spec:
  vaultPath: database/primary
```

Untuk Box `notes` dengan mount `kv`, contoh ini membaca `kv/kontiner/notes/database/primary`. Beberapa workload dapat merujuk `app-config` lewat `secrets:` untuk file atau `secretEnvFrom:` untuk env. Tambah, ubah, atau hapus key cukup di Vault. Proyeksi file mengikuti versi baru tanpa restart. Env diinjeksi di memori saat startup, sehingga perubahan env berlaku setelah instance dibuat ulang. Validasi nama file atau variabel dan tolak benturan dengan env eksplisit sebelum menjalankan aplikasi.

Satu server Vault dan satu pemasangan plugin untuk Box `notes` cukup untuk lima workload berikut. Setiap baris menggunakan satu objek `ExternalSecret`. Workload yang berbagi konfigurasi bisa merujuk objek yang sama.

| Workload | `ExternalSecret` dan `secretEnvFrom[].ref` | `spec.vaultPath` |
| --- | --- | --- |
| `api` | `api-config` | `api` |
| `worker` | `worker-config` | `worker` |
| `scheduler` | `scheduler-config` | `scheduler` |
| `web` | `web-config` | `web` |
| `reporter` | `reporter-config` | `reporter` |

Proyeksi env dilakukan sebelum proses workload dijalankan. Nilai hanya berada di jalur runtime dalam memori dan di environment proses. Tolak nama env yang tidak valid, nilai yang mengandung NUL, dan benturan antar-Secret. Rotasi di Vault tidak memicu restart otomatis. Saat memakai proyeksi file, key yang hilang dari versi valid juga dihapus dari direktori mount.

Plugin membandingkan identitas sumber dan versi Vault dengan metadata Secret agar restart plugin tetap idempoten. Saat pembacaan Vault gagal, pertahankan Secret terakhir, laporkan kegagalan sinkronisasi, dan retry dengan backoff. Operator dapat mencabut salinan melalui `kt secret delete` setelah sumber dihapus. Uji rotasi hingga file workload berubah dalam dua menit, penolakan akses lintas Box, dan pemulihan setelah Vault kembali. Untuk TLS, agent ingress memvalidasi sertifikat dan kunci dari versi Secret yang sama sebelum reload. [Paket dan setup plugin](plugins/external-secret-operator-vault/README.md)

**Init native.** Profil menyediakan file dan perintah bootstrap. Saat membuat revisi, override workload menggantikan env berdasarkan nama, file berdasarkan path, secret berdasarkan mode dan target, serta perintah yang diisi. Tolak duplikat kunci dalam satu lapis. Init berjalan setelah network, mount, dan secret tersedia, dengan batas waktu dan isolasi workload. Init dijalankan pada setiap instance baru, termasuk restart, move, resize, dan scale-out. Retry dapat mengulang command setelah kegagalan parsial. Command harus idempoten dan migrasi database bersama dijalankan melalui job terpisah. Startup tidak lanjut saat `InitFailed`.

**Cloud-init opsional.** Untuk image sistem yang kompatibel dengan cloud-init, seed NoCloud lokal read-only membawa `vendor-data` dari profil, `user-data` dari workload, dan `meta-data` hasil agent. Gunakan ID instance baru sebagai `instance-id` dan encode nilainya sebagai skalar YAML. Agent menyiapkan seed di staging khusus instance dan mempublikasikannya setelah semua file selesai ditulis. Nilai Vault hanya dikirim lewat jalur secret terpisah. Simpan state cloud-init di rootfs sementara. Kontiner tetap mengelola jaringan dan menunggu tahap init yang diperlukan sebelum menyatakan instance ready. [Incus](https://linuxcontainers.org/incus/docs/main/cloud-init/) · [NoCloud](https://docs.cloud-init.io/en/latest/reference/datasources/nocloud.html)

## Scaling

| Mode | Perilaku |
| --- | --- |
| `manual` | Operator menetapkan jumlah replika, resource request, dan limit. |
| `horizontal` | HPA mengatur replika workload stateless di antara nilai minimum dan maksimum menggunakan CPU relatif terhadap CPU request. |
| `verticalRecommend` | Controller memberi rekomendasi CPU dan memori. Operator menyetujuinya melalui revisi baru, lalu mengganti instance atau melakukan move bila node saat ini tidak cukup. |

Worker menghitung penggunaan CPU dari delta counter cgroup. Untuk sampel replika ready yang lengkap, gunakan rasio total CPU terpakai terhadap total CPU request. Jumlah target adalah pembulatan ke atas dari jumlah replika saat ini dikali rasio penggunaan terhadap target, dengan batas min/max. Gunakan cooldown dan stabilisasi untuk scale-down. Tunda scale-down ketika sampel hilang, rollout berlangsung, atau replika belum ready. Laporkan replika yang tidak dapat ditempatkan sebagai pending capacity. Pada versi awal, HPA memiliki minimum satu replika dan setiap workload memilih satu mode scaling.

Rekomendasi vertikal mempertimbangkan penggunaan berkelanjutan, puncak memori, throttling CPU, dan OOM. Pastikan kapasitas untuk penggantian sebelum memulai drain.

## Contoh manifest dan CLI

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata:
  name: notes
spec:
  members:
    - { kind: Volume, name: notes-data }
    - { kind: Workload, name: notes }
    - { kind: ExternalSecret, name: notes-config }
    - { kind: ExternalSecret, name: notes-tls }
    - { kind: Service, name: notes }
    - { kind: Ingress, name: notes }
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: notes
spec:
  image: registry.lab.example/notes:1.0
  replicas: 1
  resources:
    requests: { cpu: 250m, memory: 128Mi }
    limits: { cpu: 500m, memory: 256Mi, pids: 128 }
  volumes:
    - { name: notes-data, mountPath: /var/lib/notes }
  readiness: { path: /ready, port: 3000 }
  init:
    profile: web-defaults
    command: ["/app/notes", "prepare"]
    timeout: 30s
  secrets:
    - { ref: notes-config, mountPath: /run/secrets/notes }
  scaling: { mode: verticalRecommend }
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata:
  name: notes-config
spec:
  vaultPath: app/config
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata:
  name: notes-tls
spec:
  vaultPath: ingress/tls
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata:
  name: notes
spec:
  host: notes.lab.example
  path: /
  service: notes
  tlsRef: notes-tls
```

```bash
kt context add lab --server https://kontiner.lab.example
kt login --context lab
kt volume create notes-data --node worker-a
kt apply -f notes.yaml --dry-run
kt apply -f notes.yaml --wait
kt get boxes
kt describe box notes
kt get workloads
kt describe workload notes
kt logs notes --phase init
kt restart notes --wait
kt move notes --to worker-b --wait
kt recommend resources notes
kt volume backup notes-data --wait
kt rollback box notes --wait
kt delete box notes
```

Apply dan rollback box mengembalikan satu ID operasi yang mengagregasi operasi tiap anggota; status box melaporkan kemajuan dan alasan gagal per anggota. Mutasi mengembalikan ID operasi. `--wait` menunggu hasil, dan timeout CLI tidak membatalkan operasi. Gunakan `kt operation wait OP_ID` untuk melanjutkan pemantauan. Rekomendasi resource diterapkan dengan `kt resize notes --recommendation REC_ID --wait`. `get` dan `describe` menyediakan keluaran `-o json`. Dalam lingkup dan masa retensi kunci idempotensi, retry dengan request identik mengembalikan operasi asli. Penggunaan kunci yang sama dengan payload berbeda menghasilkan konflik. Simpan indeks selama operasi masih aktif. Operasi yang menyentuh workload atau volume yang sama harus memegang reservasi eksklusif. Untuk operasi multiobjek, buat operasi, indeks, dan reservasi dalam satu transaksi atau sediakan rekonsiliasi untuk memulihkan kegagalan parsial. Pemilik operasi melepas reservasi setelah efek operasi aman.

## Kegagalan, observabilitas, dan upgrade

| Skenario | Perilaku |
| --- | --- |
| Master atau etcd berhenti | Instance yang berjalan tetap hidup. Traefik mempertahankan rute terakhir yang berhasil dibaca saat master tidak terjangkau. Mutasi dan assignment baru menunggu pemulihan. |
| Worker terputus | Instance yang berjalan tetap hidup. Agent memerlukan otorisasi terbaru untuk membuat pengganti atau memasang volume writable. Master menarik rute node yang tidak terjangkau dan dapat mengganti replika stateless. |
| Registry atau Vault tidak tersedia | Registry yang tidak tersedia dapat dilayani dari cache digest. Jika Vault putus, plugin tetap mempertahankan Secret terakhir dan melaporkan sinkronisasi tertunda. Instance tanpa Secret wajib menunggu. |
| Ingress gagal | Workload tetap berjalan. Pada topologi satu ingress, alamat layanan menunggu pemulihan proxy. |
| Disk menipis | Hentikan placement dan staging baru, laporkan tekanan disk, dan bersihkan cache yang tidak direferensikan. Volume aktif dan backup yang masih dalam retensi dilindungi. |

Expose metrik node, penempatan tertunda, probe gagal, restart, disk, volume move, dan generasi ingress. Prometheus sebagai layanan infrastruktur men-scrape endpoint metrik master, worker, agent, dan NGINX melalui discovery target dari API. Metrik domain diekspos oleh exporter Kontiner bawaan pada master dan agent dalam format Prometheus, melengkapi metrik node dan container standar, dengan label domain (workload, instance, volume, box, revisi, operation, dan worker) agar selaras dengan dashboard bawaan dan korelasi log. Grafana menyatukan metrik Prometheus dan log Loki, dengan dashboard bawaan yang di-provision saat startup untuk cluster dan node, workload dan instance, volume serta move, Service/Ingress dan NGINX, scaling/HPA, dan control plane (etcd dan API). Kaitkan event dan log dengan workload ID, instance ID, serta operation ID. Kirim log ke Grafana Loki dengan indeks workload, worker, dan box. Simpan instance ID, revisi, dan operation ID sebagai structured metadata. Majukan checkpoint pengiriman setelah Loki mengonfirmasi batch. Respons yang hilang dapat menyebabkan batch dikirim ulang. Laporkan gap bila retensi lokal sudah menghapus segmen yang diperlukan. Stdout/stderr digabung per instance dengan label stream dan tetap tersedia lewat `kt logs` saat Loki tidak terjangkau. Batasi ukuran record dan buffer parsial, rotasi berdasarkan ukuran serta jumlah segmen, dan terapkan kuota node serta retensi untuk instance yang sudah dihapus. Nilai secret tidak boleh masuk log. Sediakan pemeriksaan kompatibilitas master/worker dan versi skema manifest. Uji restore backup sebelum upgrade control plane. Upgrade worker melalui cordon dan drain, satu node setiap kali, dengan pengecekan kapasitas untuk pengganti.

## Tahapan implementasi dan kriteria penerimaan

1. **Runtime pada satu worker.** Jalankan preflight di worker Btrfs dan jalankan image OCI privat dengan runc tanpa master. Verifikasi namespace, limit, readiness, exit status, log, serta cleanup, lalu restart. ID instance berubah dan data volume tetap ada.
2. **Master dan dua worker.** Uji enrollment, placement, dan move Btrfs. Putus transfer, coba start bersamaan dengan move, lalu simulasikan hilangnya respons commit dan restart controller. Operasi harus dapat dilanjutkan dan tujuan hanya dapat menulis setelah handoff.
3. **Service, Ingress, Vault, dan init.** Verifikasi DNS privat, TLS publik, pembaruan rute Traefik dan drain, konfigurasi dari Vault untuk UID non-root, serta readiness NoCloud pada image yang kompatibel. Saat move, alamat tetap stabil dan backend baru muncul setelah readiness. Matikan master saat trafik berlangsung dan verifikasi trafik ke backend sehat tetap berjalan.
4. **Scaling dan pemulihan.** Naikkan beban aplikasi stateless, cek HPA dan drain scale-down, terapkan resize stateful, lalu restore backup ke volume baru. Uji startup saat Vault gagal, worker hilang sebelum commit move, dan penarikan rute saat reload NGINX gagal.
5. **HA bila dibutuhkan.** Gunakan tiga anggota etcd, controller dengan pemilihan leader, endpoint API stabil, dan ingress redundan. Uji kehilangan satu master dan satu ingress secara terpisah.

Keputusan yang masih terbuka untuk deployment adalah subnet dan domain privat, backend backup off-node, target RPO/RTO, metode fencing, dan apakah jaringan mendukung floating IP. Desain MVP mengasumsikan Btrfs lokal, HTTP(S), cluster yang saling dipercaya, dan satu writer per volume. Live migration proses, storage terdistribusi, dan isolasi runtime untuk tenant yang menjalankan kode yang saling tidak dipercaya berada di luar MVP.
