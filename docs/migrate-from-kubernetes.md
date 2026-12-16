# Migrasi dari Kubernetes

`kt migrate k8s` mengubah manifest Kubernetes menjadi manifest Box Kontiner. Perintah ini berjalan offline: tidak menghubungi cluster Kubernetes maupun master Kontiner. Setiap namespace menjadi satu Box.

## Langkah singkat

```sh
# 1. Ekspor objek satu namespace dari Kubernetes.
kubectl get deploy,sts,ds,svc,ing,cronjob,hpa,cm,secret,pvc -n shop -o yaml > shop-k8s.yaml

# 2. Konversi.
kt migrate k8s -f shop-k8s.yaml --out migrasi
#   Box shop (namespace shop) -> migrasi/shop
#     20 note(s) in migrasi/shop/NOTES.md
#     valid; review NOTES.md, then run migrasi/shop/apply.sh

# 3. Baca NOTES.md, perbaiki box.yaml bila perlu, lalu apply.
migrasi/shop/apply.sh
```

`-f` menerima berkas, direktori (semua `*.yaml`, `*.yml`, `*.json` di dalamnya, misalnya folder manifest atau output `helm template`), atau `-` untuk stdin. Opsi `-f` boleh diulang.

| Opsi | Default | Keterangan |
| --- | --- | --- |
| `--out DIR` | `kontiner-migration` | Direktori hasil, satu subdirektori per Box |
| `--namespace NS` | semua | Hanya konversi namespace ini |
| `--box NAME` | nama namespace | Nama Box, hanya bila input berisi satu namespace |
| `--default-cpu`, `--default-memory` | `100m`, `128Mi` | Request untuk container yang tidak punya request maupun limit |

## Hasil

Di `DIR/BOX/`:

- `box.yaml` berisi manifest Box. Manifest ini sudah diperiksa dengan parser Kontiner yang sama dengan `kt apply`.
- `NOTES.md` berisi semua yang diubah atau dibuang, serta masalah yang harus diperbaiki sebelum apply.
- `secrets/` berisi nilai Secret Kubernetes yang dipakai Box, satu berkas per kunci (direktori `0700`, berkas `0600`). Hapus setelah apply.
- `apply.sh` menjalankan `kt secret set` untuk setiap Secret, lalu `kt apply -f box.yaml --wait`. Nilai Secret tidak pernah ditulis di `box.yaml`, `apply.sh`, atau output perintah.

Kode keluar `1` berarti ada Box yang masih ditolak validasi. Semua berkas tetap ditulis, dan daftar masalah ada di output serta di bagian atas `NOTES.md`.

## Pemetaan

| Kubernetes | Kontiner |
| --- | --- |
| Deployment, StatefulSet | Workload. Container utama memakai nama Service yang memilihnya, sehingga nama DNS tetap sama. |
| Container tambahan (sidecar) | Workload terpisah `<workload>-<container>`. Tidak lagi berbagi `localhost` atau volume pod. |
| DaemonSet | Workload dengan 1 replika |
| Service ClusterIP | Service (`http` bila dipakai Ingress, bernama `http`, atau `appProtocol: http`; selain itu `tcp`). Service multi-port menjadi satu Service per port. |
| Service NodePort, LoadBalancer | Service `type: NodePort` (nodePort dipertahankan bila dalam 30000–32767) |
| Service headless | Tidak perlu Service: nama workload di-resolve langsung ke instance |
| Ingress | Satu Ingress per host dan path. `tls.secretName` menjadi `tlsRef`. |
| CronJob | CronJob. `CRON_TZ=`/`TZ=` dan `@daily` dan sejenisnya diterjemahkan. |
| HorizontalPodAutoscaler | `scaling: horizontal` dengan target CPU pada workload sasarannya |
| ConfigMap (env, envFrom, volume) | `env` dan `files` (berkas read-only) |
| Secret di env | Berkas `/run/secrets/<secret>/<key>` dan env `<NAMA>_FILE` yang menunjuk ke berkas itu |
| Secret sebagai volume | `secrets:` di path yang sama |
| PVC, volumeClaimTemplates | Volume `<box>-<claim>`, satu penulis, replika maksimal 1 |
| `securityContext.runAsUser`/`runAsGroup` | `user: UID[:GID]` |
| `readinessProbe.httpGet` | `readiness` (port bernama di-resolve) |

Alamat Service Kubernetes di env dan berkas konfigurasi ditulis ulang. Contohnya `postgres.shop.svc.cluster.local` menjadi `postgres` dan `http://api:80` menjadi `http://api:8080`. DNS Kontiner mengarah langsung ke instance, jadi klien memakai port container, bukan port Service. Nama tanpa port tidak diubah, karena belum tentu merujuk ke Service.

Yang dibuang dan dicatat di `NOTES.md`: init container, liveness/startup probe, probe non-HTTP, `emptyDir`, `hostPath`, `subPath` volume, `hostNetwork`, nodeSelector/affinity/toleration, imagePullSecret, ServiceAccount, anotasi Ingress, NetworkPolicy (Box sudah terisolasi), Job sekali jalan, dan kind lain yang tidak punya padanan.

## Yang perlu dikerjakan manual

- **Port di bawah 1024.** Workload berjalan tanpa capability, jadi aplikasi harus listen di port 1024 ke atas dan Service yang memetakan port. Contohnya, ganti `nginx` dengan `nginxinc/nginx-unprivileged` di 8080. Validasi menolak `targetPort` di bawah 1024.
- **Secret sebagai env.** Aplikasi harus membaca berkas Secret. Banyak image resmi (postgres, mysql, mariadb) sudah membaca `*_FILE`.
- **Data volume.** `apply` membuat volume kosong. Hentikan workload di Kubernetes, salin isi PVC ke volume Kontiner, lalu jalankan workload-nya. Bila mount memakai `subPath`, salin isi subdirektori itu ke tingkat teratas volume.
- **Registry privat.** Beri worker akses ke registry image sebelum apply.
- **Pindah trafik.** Arahkan DNS host Ingress ke worker yang menjalankan Traefik, lalu scale workload Kubernetes ke 0 setelah Box melayani trafik.
