# Panduan Operator Kontiner

Panduan ini menjelaskan cara menyiapkan dan mengoperasikan cluster Kontiner kecil. Untuk latar belakang arsitektur lengkap, baca [DESIGN.md](../DESIGN.md).

Mulai dari [Quick start](../README.md#quick-start): instal master, instal worker node, lalu CLI. Untuk memasang langkah demi langkah dari checkout repositori, lihat [Instal dari source](install-from-source.md). Status fitur dan uji penerimaan dilacak di [tasks.md](../tasks.md).

## Daftar isi

1. [Konsep](concepts.md) — model objek: Box, Workload, Revision, Instance, Volume, Service, Ingress, Operation.
2. [Setup master](setup-master.md) — installer, opsi, worker sistem, identitas, dan token enrollment.
3. [Setup worker node](setup-worker.md) — prasyarat host, installer, opsi, dan detail enrollment.
   [Instal dari source](install-from-source.md) — build `kt` dan pasang master, worker, dan CLI secara manual.
4. [Deploy sebuah Box](deploy-box.md) — menulis manifest, apply, rollback, dan delete.
5. [Jaringan dan Service](networking.md) — Service privat, DNS, NGINX Ingress, dan TLS dari Secret Kontiner.
6. [Observability](observability.md) — log (Loki), metrik (Prometheus), dan dashboard Grafana bawaan.
7. [Uji kegagalan di lab](testing.md) — load balancing, worker hilang, tekanan disk, dan control plane hilang.
8. [Deployment lab](lab.md) — topologi dan langkah membangun cluster lab dari nol.
9. [Sertifikat dan rotasi](certificates.md) — identitas worker, perpanjangan otomatis, API, CA, dan TLS publik.
10. [Upgrade bertahap](upgrade.md) — aturan versi master/worker, urutan upgrade, dan rollback.
11. [SDK Go](sdk.md) — client Go publik: apply, wait, Box/workload, node, operasi.
12. [Secret dan plugin Vault](../DESIGN.md#secret-vault-dan-inisialisasi-ala-incus) — rancangan Secret store dan External Secret Operator Vault.
13. [Migrasi dari Kubernetes](migrate-from-kubernetes.md) — `kt migrate k8s`: konversi manifest Kubernetes ke Box, Secret, dan volume.

## Topologi target MVP

Satu master (API, scheduler, etcd), dua worker Linux (agent, runc, Btrfs), satu NGINX ingress, registry OCI privat, penyimpanan backup, dan stack observability (Prometheus, Loki, Grafana). Vault dapat ditambahkan sebagai sumber Secret melalui plugin. Cluster diasumsikan saling dipercaya, memakai Btrfs lokal dan HTTP(S).

etcd berjalan tertanam di proses master secara default. Di host master,
installer juga menjalankan `master-worker-node` khusus Box sistem seperti
monitoring dan operator Vault. Workload aplikasi dijadwalkan di worker biasa.
Layanan stateful menyimpan data pada volume Btrfs bernama.
