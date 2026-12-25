# Storage Configuration

Foundry uses a Kubernetes-native storage architecture with Longhorn for block storage and SeaweedFS for S3-compatible object storage.

## Architecture Overview

```
┌─────────────────────────────────────────────────────────────────────┐
│  Worker Nodes                                                        │
│  - Longhorn uses directory on existing filesystem                   │
│  - Each node contributes storage capacity                           │
│  - Replicas distributed across nodes                                │
└─────────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────────┐
│  Longhorn                                                           │
│  - Provides StorageClass for all PVCs                               │
│  - Handles replication across nodes                                 │
│  - Snapshots and backup capabilities                                │
└─────────────────────────────────────────────────────────────────────┘
                              │
                              ▼
┌─────────────────────────────────────────────────────────────────────┐
│  SeaweedFS (S3-compatible object storage)                           │
│  - Runs on Longhorn PVCs                                            │
│  - Provides S3 API for Velero, Loki, etc.                           │
│  - High performance and scalable                                    │
└─────────────────────────────────────────────────────────────────────┘
```

## Storage Backends

### Longhorn (Recommended)

Longhorn provides distributed block storage for Kubernetes with built-in replication.

**Features:**
- Distributed across nodes (no single point of failure)
- Automatic replication (configurable replica count)
- Snapshot and backup support
- No RAID required (Longhorn handles redundancy)

**Configuration:**
```yaml
storage:
  backend: longhorn
  longhorn:
    replica_count: 3
    data_path: /var/lib/longhorn
    default_data_locality: best-effort
    node_disks:
      worker-1:
        path: /data/persistent-storage
        storage_reserved: 107374182400
```

The `node_disks` map is optional. Each key is a Kubernetes node name. The
`path` value must be an absolute path on that node. Mount the disk before you
install Longhorn. The `storage_reserved` value is the number of bytes that
Longhorn must not use. Foundry adds or updates the `foundry-managed` disk. It
does not remove other Longhorn disks from the node.

### Local-Path (Simple)

K3s bundled local-path provisioner for single-node or development clusters.

**Configuration:**
```yaml
storage:
  backend: local-path
```

### NFS (External Storage)

NFS subdir provisioner for existing NFS servers.

**Configuration:**
```yaml
storage:
  backend: nfs
  nfs:
    server: nfs.example.local
    path: /exports/k8s
```

## Object Storage (SeaweedFS)

SeaweedFS provides S3-compatible object storage for services that need it:
- **Velero**: Cluster backups
- **Loki**: Log storage
- **Zot**: Container image storage (optional)

### Why SeaweedFS?

- High performance and scalable
- S3-compatible API
- Runs on Longhorn PVCs (no external dependencies)
- Designed for self-hosted environments
- Active development and community

### Configuration

```yaml
seaweedfs:
  enabled: true
  replicas: 3
  storage_size: 100Gi
  buckets:
    - velero
    - loki
```

### Master and Filer Storage

The SeaweedFS master keeps its Raft state in `-mdir`, and the filer keeps every
file's name and location in its store (leveldb2 by default). If the filer store
is lost, the file data is still on the volume servers but can no longer be found
by name, so S3 buckets look empty.

`metadata_storage` controls where the master and filer keep this data:

| Value | Where it lives |
|-------|----------------|
| `persistentVolumeClaim` | A PVC per pod (`master`: 1Gi, `filer`: 5Gi), using `storage_class` |
| `hostPath` | A directory on the node running the pod (`/ssd/seaweed-master/`, `/storage/filer_store`), the chart default |

Left unset, a **new install** uses `persistentVolumeClaim`, and an **existing
release** keeps `hostPath`. Kubernetes cannot change a StatefulSet's volumes in
place, so switching an existing release needs the migration below. A hostPath
does not follow a rescheduled pod: if the master or filer moves to another node,
it starts with an empty directory.

```yaml
seaweedfs:
  storage_class: longhorn
  metadata_storage: persistentVolumeClaim
```

#### Migrating an existing release from hostPath to PVCs

S3 is unavailable for the duration (about 10 minutes). Pause anything that
writes to SeaweedFS first, such as database backup schedules. The approach is to
create the PVCs the StatefulSets will claim and fill them before Helm recreates
the StatefulSets, so the master and filer never start empty.

1. Record each bucket's size so you can compare afterwards:
   `printf 'fs.du /buckets/<bucket>\n' | kubectl -n seaweedfs exec -i seaweedfs-master-0 -- weed shell -filer=seaweedfs-filer:8888`
   (avoid `fs.meta.save` on large buckets: it can run the filer out of memory).
2. Scale the S3 gateway, filer and master to 0. Leave the volume servers running.
3. On the node they ran on, back up the directories:
   `tar -C / -czf /root/seaweedfs-meta.tgz storage/filer_store ssd/seaweed-master`
4. Create the PVCs with the names the StatefulSets expect,
   `data-seaweedfs-seaweedfs-master-0` (1Gi) and `data-filer-seaweedfs-filer-0`
   (5Gi), using your `storage_class`.
5. Run a Job pinned to that node that mounts both hostPaths read-only and both
   PVCs, copies `/ssd/seaweed-master/` into the master PVC and
   `/storage/filer_store` into the filer PVC (`cp -a src/. dst/`), and compares
   checksums. Give it `ttlSecondsAfterFinished` so it removes itself.
6. Delete the filer and master StatefulSets without touching their data:
   `kubectl -n seaweedfs delete statefulset seaweedfs-filer seaweedfs-master --cascade=orphan`
7. Set `metadata_storage: persistentVolumeClaim` and run
   `foundry component install seaweedfs`. Helm recreates the StatefulSets, and
   they adopt the filled PVCs.
8. Check the filer log shows the same `filer.store.id` as before, compare bucket
   sizes with step 1, and run a backup to prove writes work.

The old directories are left in place, so setting `metadata_storage: hostPath`
and reinstalling rolls back.

### S3 Endpoint

Once deployed, SeaweedFS is accessible at:
```
http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333
```

Services like Loki and Velero are automatically configured to use this endpoint.

## Commands

List storage configuration:
```bash
foundry storage list
```

Provision storage:
```bash
foundry storage provision my-data --size 10Gi
foundry storage pvc list --namespace default
foundry storage pvc delete my-data --namespace default
```

## Disk Recommendations

**Worker Nodes:**
- Single partition with OS and data
- Longhorn uses a directory (e.g., `/var/lib/longhorn`)
- No RAID needed (Longhorn handles replication)

**Storage Nodes (Optional):**
- Dedicated storage nodes with additional disks
- Each disk mounted separately (no RAID)
- Longhorn uses each mount point

## Component Dependencies

Install order is handled automatically:

1. **Longhorn** (provides StorageClass)
2. **SeaweedFS** (uses Longhorn PVCs, provides S3)
3. **Loki** (uses SeaweedFS for log storage)
4. **Velero** (uses SeaweedFS for backup storage)

## Troubleshooting

### Check Longhorn Status

```bash
kubectl -n longhorn-system get pods
kubectl -n longhorn-system get storageclass
```

### Check SeaweedFS Status

```bash
kubectl -n seaweedfs get pods
kubectl -n seaweedfs get svc
```

### Verify S3 Connectivity

```bash
# Port-forward SeaweedFS S3 gateway
kubectl -n seaweedfs port-forward svc/seaweedfs-s3 8333:8333

# Test with aws-cli
aws --endpoint-url http://localhost:8333 s3 ls
```
