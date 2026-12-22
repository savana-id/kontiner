# Backups

`kt backup` copies a host's data to an S3-compatible bucket every day, encrypted, and restores it.

| Host | What is backed up |
|---|---|
| Worker | every volume on it |
| Master | the cluster state, the CA, the enrollment tokens, the key of the Secrets, and the system worker's volumes |

- **Apps keep running.** A volume is copied from a Btrfs snapshot. It holds what a power cut at that moment would leave: databases such as PostgreSQL recover from that by themselves. An app that cannot needs its own dump.
- **Encrypted on the host** with [age](https://age-encryption.org). Hosts hold only the public key, so neither the bucket's provider nor someone on a host can read old backups.
- **Kept:** every copy of the last two days, then the newest of each of 7 days and 4 weeks. Old copies of an item are deleted only after a new one of it was stored. Backups of a deleted volume stay until you delete them from the bucket.
- **Not covered:** images, stateless containers, and the state in an [external etcd](setup-master.md#ha-optional), which needs etcd's own backup.

## Set up

1. On your own computer, make the key pair. **Keep the private key safe, with a second copy, and away from the cluster. Without it no backup can be restored.**

   ```sh
   kt backup keygen --out kontiner-backup.key
   ```

2. Create a bucket and an access key that can read, write, list, and delete in that bucket only.

3. On every node, write the settings (`sudo install -m 0600 /dev/null /etc/kontiner/backup.env`, then edit it):

   ```sh
   KONTINER_BACKUP_ENDPOINT=https://s3.example.com
   KONTINER_BACKUP_REGION=
   KONTINER_BACKUP_BUCKET=my-backups
   KONTINER_BACKUP_PREFIX=lab
   KONTINER_BACKUP_ACCESS_KEY_ID=...
   KONTINER_BACKUP_SECRET_ACCESS_KEY=...
   KONTINER_BACKUP_PUBLIC_KEY=age1...
   KONTINER_BACKUP_SKIP=prometheus-data loki-data
   ```

   `REGION` may stay empty if the provider has none, `PREFIX` is an optional folder in the bucket, and `SKIP` lists volumes to leave out.

4. Turn on the daily backup, around 02:30, and make the first one:

   ```sh
   sudo kt backup enable
   sudo kt backup run
   ```

A host that is off at that time makes its backup when it is back. A host that is broken into can also delete backups with its access key: turn on versioning or object lock in the bucket if the provider has it.

## Check

```sh
sudo kt backup list               # all nodes: the newest copy of everything
sudo kt backup list shop-data     # every copy of one volume
journalctl -u kontiner-backup     # what the last run did
```

`Old` marks something without a backup in the last 26 hours, `Never backed up` a volume of this host without any. Test a restore from time to time.

## Restore a volume

A restore always makes a new volume and never changes an existing one. Run it on the node that should hold it. `--identity -` reads the private key from standard input, so it need not be stored on the node:

```sh
ssh NODE sudo kt backup restore shop-data --as shop-data-2 --identity - < kontiner-backup.key
```

If `sudo` asks for a password there, copy the key to the node, pass its path to `--identity`, and delete it afterwards.

- `--at TIME` picks an older copy, with a time from `kt backup list NAME`.
- `--node NODE` restores a volume that was on another node, for example one that is lost.

Then use the new volume in the manifest (the Volume member and the Workload's `volumes`) and `kt apply` it. The old volume stays until you delete it.

## Rebuild the master

On a new host with the same address, install the master with the same version, set up `/etc/kontiner/backup.env`, then:

```sh
sudo kt backup restore --master --node master-worker-node --out /root/restore --identity kontiner-backup.key
sudo systemctl stop kontiner-control-plane.target kontiner-master kontiner-master-worker
cd /var/lib/kontiner-master && sudo mv master master.new
sudo install -d -m 0700 -o kontiner-master -g kontiner-master master
sudo sh -c 'cd /root/restore && cp -a pki tokens.json /var/lib/kontiner-master/master/ && { [ ! -e secrets.key ] || cp -a secrets.key /var/lib/kontiner-master/master/; }'
sudo chown -R kontiner-master: master
sudo install -m 0600 -o kontiner-master -g kontiner-master /root/restore/state.json state.json
sudo -u kontiner-master kt master restore --data-dir /var/lib/kontiner-master --from /var/lib/kontiner-master/state.json
sudo systemctl start kontiner-control-plane.target
kt restore status
```

Afterwards delete `/root/restore`, `state.json`, and `master.new`: they hold private keys. See [Backup and recovery](setup-master.md#backup-and-recovery) for the hold after a restore.

## Without Kontiner

A backup is a plain tar file, compressed and encrypted. With `age`, `zstd`, and `tar`:

```sh
age -d -i kontiner-backup.key 20261222T023000Z.tar.zst.age | zstd -d | tar x
```
