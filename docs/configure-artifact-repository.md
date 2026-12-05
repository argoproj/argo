# Configuring Your Artifact Repository

To run Argo workflows that use artifacts, you must configure and use an artifact
repository. Argo supports any S3 compatible artifact repository such as AWS, GCS
and MinIO. This section shows how to configure the artifact repository.
Subsequent sections will show how to use it.

| Name | Inputs | Outputs | Garbage Collection |
|---|---|---|---|
| Artifactory | Yes | Yes | No |
| Azure Blob | Yes | Yes | Yes |
| GCS | Yes | Yes | Yes |
| Git | Yes | No | No |
| HDFS | Yes | Yes | No |
| HTTP | Yes | Yes | No |
| OSS | Yes | Yes | Yes |
| Plugin | Yes | Yes | Possible |
| Raw | Yes | No | No |
| S3 | Yes | Yes | Yes |

The actual repository used by a workflow is chosen by the following rules:

1. Anything explicitly configured using [Artifact Repository Ref](artifact-repository-ref.md). This is the most flexible, safe, and secure option.
2. From a config map named `artifact-repositories` if it has the `workflows.argoproj.io/default-artifact-repository` annotation in the workflow's namespace.
3. From a workflow controller config-map.

## Security

The credentials for an artifact repository are its access boundary.
The artifact key, including any prefix from `keyFormat`, is not.
Argo Workflows explicitly allows path traversal, where a key containing "../" may allow users to traverse up the "directory structure".
This applies to every way an artifact is read or written, including downloads through the Argo Server UI and API.
Anyone who can use those credentials can reach anything the credentials allow.

You should ensure that the credentials provided to your workflow limit access to the artifacts you wish users to be able to access.

In `client` [auth mode](argo-server-auth-mode.md), the Argo Server reads the artifact repository's Secret with the user's own bearer token.
So a user who can download artifacts from a namespace can already read that namespace's artifact repository credentials.
In `sso` mode, the Argo Server reads the Secret with its own service account, or with the user's mapped service account if [SSO RBAC](argo-server-sso.md#sso-rbac) is enabled.

### Isolating Namespaces

To keep namespaces apart, give each namespace its own artifact repository, with credentials that can't reach other namespaces' objects:

1. Choose a bucket per namespace, or a key prefix per namespace in a shared bucket.
1. Create credentials that can only access that bucket or prefix, and store them in a Secret in the namespace.
1. Create an `artifact-repositories` ConfigMap in the namespace that uses those credentials, as described in [Artifact Repository Ref](artifact-repository-ref.md).
   Add the `workflows.argoproj.io/default-artifact-repository` annotation so that workflows in the namespace use that repository by default.
   If you use a shared bucket, set `keyFormat` so that keys start with the namespace's prefix.

For example, this AWS S3 policy limits the `team-a` namespace's credentials to its own prefixes in `my-bucket`.
See [AWS S3 IAM Access](#aws-s3-iam-access) for how to attach a policy.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"],
      "Resource": [
        "arn:aws:s3:::my-bucket/team-a/*",
        "arn:aws:s3:::my-bucket/uploads/team-a/*"
      ]
    },
    {
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::my-bucket",
      "Condition": {
        "StringLike": { "s3:prefix": ["team-a/*", "uploads/team-a/*"] }
      }
    }
  ]
}
```

The Argo Server writes [uploads from the UI](#abandoned-upload-cleanup) under `uploads/{namespace}/` regardless of `keyFormat`, so a prefix-scoped policy needs to allow that prefix too.
A bucket per namespace avoids this.

### Abandoned Upload Cleanup

⚠️ When [uploading input artifacts from the UI](workflow-submitting-workflow.md), the uploaded file
is written to `uploads/{namespace}/{uuid}/{filename}` in the artifact repository before the workflow
is submitted. If the workflow is never submitted (the user navigates away, or the browser tab is
closed), that object is not tied to any workflow's lifecycle and is not automatically deleted.

Operators should configure a lifecycle/TTL rule on the `uploads/` prefix of their artifact bucket to
reclaim these abandoned uploads.

**S3**:

```json
{
  "Rules": [
    {
      "ID": "expire-abandoned-uploads",
      "Filter": { "Prefix": "uploads/" },
      "Status": "Enabled",
      "Expiration": { "Days": 7 }
    }
  ]
}
```

```bash
aws s3api put-bucket-lifecycle-configuration \
  --bucket my-artifact-bucket \
  --lifecycle-configuration file://lifecycle.json
```

**GCS**:

```json
{
  "rule": [
    {
      "action": { "type": "Delete" },
      "condition": { "age": 7, "matchesPrefix": ["uploads/"] }
    }
  ]
}
```

```bash
gcloud storage buckets update gs://my-artifact-bucket \
  --lifecycle-file=lifecycle.json
```

**OSS (Alibaba Cloud)**:

```json
{
  "Rule": [
    {
      "ID": "expire-abandoned-uploads",
      "Prefix": "uploads/",
      "Status": "Enabled",
      "Expiration": { "Days": 7 }
    }
  ]
}
```

```bash
aliyun oss lifecycle --method put oss://my-artifact-bucket lifecycle.json
```

## Configuring MinIO

For a test setup, you can install the S3 compatible server that the [quick start](quick-start.md) uses.
It runs `docker.io/pgsty/silo`, a fork of the MinIO server that keeps the S3 API and the `MINIO_*` settings:

```bash
kubectl apply -n argo -k "https://github.com/argoproj/argo-workflows//manifests/quick-start/base/minio?ref=v4.1.5"
```

This creates:

- a Deployment and a Service named `minio`, with the S3 API on port 9000 and the web console on port 9001
- a bucket named `my-bucket`
- a Secret named `my-minio-cred` with the keys `accesskey` and `secretkey`, which you can reference from the [artifact repository configuration](artifact-repository-ref.md)

The server stores data in the container file system and uses the fixed credentials `admin` and `password`, so do not use it for production artifacts.

To open the web console, forward the port and log in with these credentials:

```bash
kubectl -n argo port-forward svc/minio 9001:9001
```

If MinIO is configured to use TLS you need to set the parameter `insecure` to `false`. Additionally, if MinIO is protected by certificates generated by a custom CA, you first need to save the CA certificate in a Kubernetes secret, then set the `caSecret` parameter accordingly. This will allow Argo to correctly verify the server certificate presented by MinIO. For example:

```bash
kubectl create secret generic my-root-ca --from-file=my-ca.pem
```

```yaml
artifacts:
  - s3:
      insecure: false
      caSecret:
        name: my-root-ca
        key: my-ca.pem
      ...
```

## Configuring AWS S3

First, create a bucket:

```bash
mybucket=my-bucket-name
aws s3 mb s3://mybucket [--region xxx]
```

### AWS S3 IAM Access

Next, create a policy file.
You will attach this in one of the sections below based on your chosen authentication method.

```bash
cat > policy.json <<EOF
{
   "Version":"2012-10-17",
   "Statement":[
      {
         "Effect":"Allow",
         "Action":[
            "s3:PutObject",
            "s3:GetObject",
            "s3:DeleteObject"
         ],
         "Resource":"arn:aws:s3:::$mybucket/*"
      },
      {
         "Effect":"Allow",
         "Action":[
            "s3:ListBucket"
         ],
         "Resource":"arn:aws:s3:::$mybucket"
      }
   ]
}
EOF
```

If you do not have [Artifact Garbage Collection](walk-through/artifacts.md#artifact-garbage-collection) configured, you should remove `s3:DeleteObject` from the list of Actions above.

<!-- markdownlint-disable MD046 -- allow indentation within the admonition -->

!!! Note "Region discovery"

    Argo can discover the region of your buckets with the additional policy below.
    Without this, you must specify the region in your artifact configuration.

    ```json
          {
            "Effect":"Allow",
            "Action":[
                "s3:GetBucketLocation"
            ],
            "Resource":"arn:aws:s3:::*"
          }
        ...
    ```

<!-- markdownlint-enable MD046 -->

#### AWS S3 IRSA

IAM Roles for Service Accounts (IRSA) is the recommended Kubernetes native mechanism to authenticate to S3.
If you are using EKS, follow [the IRSA setup guide](https://docs.aws.amazon.com/eks/latest/userguide/iam-roles-for-service-accounts.html).
If not, follow the [Pod Identity Webhook self-hosted setup guide](https://github.com/aws/amazon-eks-pod-identity-webhook/blob/master/SELF_HOSTED_SETUP.md).

With the bucket and policy as described above, create an IAM role and add the policy:

```bash
aws iam create-role --role-name $mybucket-role
aws iam put-role-policy --role-name $mybucket-user --policy-name $mybucket-policy --policy-document file://policy.json
```

Attach this IAM role to a service account with an annotation:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::012345678901:role/mybucket-role
  name: myserviceaccount
  namespace: mynamespace
```

Use the service account in a workflow:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
spec:
  serviceAccountName: myserviceaccount
```

#### AWS S3 with IAM Access Keys

!!! Note "Least privilege user"
    To reduce the privileges of an access key, create a user with only the necessary permissions and no more.

With the bucket and policy described above, create an IAM user and add the policy:

```bash
aws iam create-user --user-name $mybucket-user
aws iam put-user-policy --user-name $mybucket-user --policy-name $mybucket-policy --policy-document file://policy.json
aws iam create-access-key --user-name $mybucket-user > access-key.json
```

Configure an artifact with the access keys:

```yaml
artifacts:
  - name: my-output-artifact
    path: /my-output-artifact
    s3:
      endpoint: s3.amazonaws.com
      bucket: my-s3-bucket
      key: path/in/bucket/my-output-artifact.tgz
      # The following fields are secret selectors.
      # They reference the k8s secret named 'my-s3-credentials'.
      # This secret is expected to have the keys 'accessKey' and 'secretKey',
      # containing the base64 encoded credentials to the bucket.
      accessKeySecret:
        name: my-s3-credentials
        key: accessKey
      secretKeySecret:
        name: my-s3-credentials
        key: secretKey
```

#### AWS S3 with IAM Assume Role

You can use an [IAM role](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles.html) for temporary access.

With the bucket and policy described above, create an IAM role and add the policy:

```bash
aws iam create-role --role-name $mybucket-role
aws iam put-role-policy --role-name $mybucket-user --policy-name $mybucket-policy --policy-document file://policy.json
```

Retrieve the role credentials:

```bash
aws sts assume-role --role-arn arn:aws:iam::012345678901:role/$mybucket-role
```

Configure an artifact with the credentials:

```yaml
artifacts:
  - name: my-output-artifact
    path: /my-output-artifact
    s3:
      endpoint: s3.amazonaws.com
      bucket: my-s3-bucket
      key: path/in/bucket/my-output-artifact.tgz
      # The following fields are secret selectors.
      # They reference the k8s secret named 'my-s3-credentials'.
      # This secret is expected to have the keys 'accessKey', 'secretKey', and 'sessionToken',
      # containing the base64 encoded credentials to the bucket.
      accessKeySecret:
        name: my-s3-credentials
        key: accessKey
      secretKeySecret:
        name: my-s3-credentials
        key: secretKey
      sessionTokenSecret:
        name: my-s3-credentials
        key: sessionToken
```

!!! Note "Temporary"
    IAM role credentials are temporary, so you must refresh them periodically via an external mechanism.

### AWS S3 with S3 Access Grants

You can use [S3 Access Grants](https://docs.aws.amazon.com/AmazonS3/latest/userguide/access-grants.html) for temporary, reduced scope access.
Follow the [AWS guide](https://docs.aws.amazon.com/AmazonS3/latest/userguide/access-grants-get-started.html) to set this up in your AWS account and retrieve access grant credentials.

Configure an artifact with the access grant credentials:

```yaml
artifacts:
  - name: my-output-artifact
    path: /my-output-artifact
    s3:
      endpoint: s3.amazonaws.com
      bucket: my-s3-bucket
      key: path/in/bucket/my-output-artifact.tgz
      # The following fields are secret selectors.
      # They reference the k8s secret named 'my-s3-credentials'.
      # This secret is expected to have the keys 'accessKey', 'secretKey', and 'sessionToken',
      # containing the base64 encoded credentials to the bucket.
      accessKeySecret:
        name: my-s3-credentials
        key: accessKey
      secretKeySecret:
        name: my-s3-credentials
        key: secretKey
      sessionTokenSecret:
        name: my-s3-credentials
        key: sessionToken
```

!!! Note "Temporary"
    S3 Access Grants are temporary, so you must refresh them periodically via an external mechanism.

## Configuring GCS (Google Cloud Storage)

Create a bucket from the GCP Console
(<https://console.cloud.google.com/storage/browser>).

There are 2 ways to configure a Google Cloud Storage.

### Through Native GCS APIs

- Create and download a Google Cloud service account key.
- Create a kubernetes secret to store the key.
- Configure `gcs` artifact as following in the yaml.

```yaml
artifacts:
  - name: message
    path: /tmp/message
    gcs:
      bucket: my-bucket-name
      key: path/in/bucket
      # serviceAccountKeySecret is a secret selector.
      # It references the k8s secret named 'my-gcs-credentials'.
      # This secret is expected to have the key 'serviceAccountKey',
      # containing the base64 encoded credentials
      # to the bucket.
      #
      # If it's running on GKE and Workload Identity is used,
      # serviceAccountKeySecret is not needed.
      serviceAccountKeySecret:
        name: my-gcs-credentials
        key: serviceAccountKey
```

If it's a GKE cluster, and Workload Identity is configured, there's no need to
create the service account key and store it as a Kubernetes secret,
`serviceAccountKeySecret` is also not needed in this case. Please follow the
link to configure Workload Identity
(<https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity>).

### Use S3 APIs

Enable S3 compatible access and create an access key. Note that S3 compatible
access is on a per project rather than per bucket basis.

- Navigate to Storage > Settings
  (<https://console.cloud.google.com/storage/settings>).
- Enable interoperability access if needed.
- Create a new key if needed.
- Configure `s3` artifact as following example.

```yaml
artifacts:
  - name: my-output-artifact
    path: /my-output-artifact
    s3:
      endpoint: storage.googleapis.com
      bucket: my-gcs-bucket-name
      # NOTE that, by default, all output artifacts are automatically tarred and
      # gzipped before saving. So as a best practice, .tgz or .tar.gz
      # should be incorporated into the key name so the resulting file
      # has an accurate file extension.
      key: path/in/bucket/my-output-artifact.tgz
      accessKeySecret:
        name: my-gcs-s3-credentials
        key: accessKey
      secretKeySecret:
        name: my-gcs-s3-credentials
        key: secretKey
```

## Configuring Alibaba Cloud OSS (Object Storage Service)

Create your bucket and access key for the bucket. Suggest to limit the permission
for the access key, you will need to create a user with just the permissions you
want to associate with the access key. Otherwise, you can just create an access key
using your existing user account.

Setup [Alibaba Cloud CLI](https://www.alibabacloud.com/help/en/alibaba-cloud-cli/latest/product-introduction)
and follow the steps to configure the artifact storage for your workflow:

```bash
$ export mybucket=bucket-workflow-artifect
$ export myregion=cn-zhangjiakou
$ # limit permission to read/write the bucket.
$ cat > policy.json <<EOF
{
    "Version": "1",
    "Statement": [
        {
            "Effect": "Allow",
            "Action": [
              "oss:PutObject",
              "oss:GetObject"
            ],
            "Resource": "acs:oss:*:*:$mybucket/*"
        }
    ]
}
EOF
$ # create bucket.
$ aliyun oss mb oss://$mybucket --region $myregion
$ # show endpoint of bucket.
$ aliyun oss stat oss://$mybucket
$ #create a ram user to access bucket.
$ aliyun ram CreateUser --UserName $mybucket-user
$ # create ram policy with the limit permission.
$ aliyun ram CreatePolicy --PolicyName $mybucket-policy --PolicyDocument "$(cat policy.json)"
$ # attach ram policy to the ram user.
$ aliyun ram AttachPolicyToUser --UserName $mybucket-user --PolicyName $mybucket-policy --PolicyType Custom
$ # create access key and secret key for the ram user.
$ aliyun ram CreateAccessKey --UserName $mybucket-user > access-key.json
$ # create secret in demo namespace, replace demo with your namespace.
$ kubectl create secret generic $mybucket-credentials -n demo\
  --from-literal "accessKey=$(cat access-key.json | jq -r .AccessKey.AccessKeyId)" \
  --from-literal "secretKey=$(cat access-key.json | jq -r .AccessKey.AccessKeySecret)"
$ # create configmap to config default artifact for a namespace.
$ cat > default-artifact-repository.yaml << EOF
apiVersion: v1
kind: ConfigMap
metadata:
  # If you want to use this config map by default, name it "artifact-repositories". Otherwise, you can provide a reference to a
  # different config map in `artifactRepositoryRef.configMap`.
  name: artifact-repositories
  annotations:
    # If you want to use a specific key, put that key into this annotation.
    workflows.argoproj.io/default-artifact-repository: default-oss-artifact-repository
data:
  default-oss-artifact-repository: |
    oss:
      endpoint: http://oss-cn-zhangjiakou-internal.aliyuncs.com
      bucket: $mybucket
      # accessKeySecret and secretKeySecret are secret selectors.
      # It references the k8s secret named 'bucket-workflow-artifect-credentials'.
      # This secret is expected to have the keys 'accessKey'
      # and 'secretKey', containing the base64 encoded credentials
      # to the bucket.
      accessKeySecret:
        name: $mybucket-credentials
        key: accessKey
      secretKeySecret:
        name: $mybucket-credentials
        key: secretKey
EOF
# create cm in demo namespace, replace demo with your namespace.
$ k apply -f default-artifact-repository.yaml -n demo
```

You can also set `createBucketIfNotPresent` to `true` to tell the artifact driver to automatically create the OSS bucket if it doesn't exist yet when saving artifacts. Note that you'll need to set additional permission for your OSS account to create new buckets.

### Alibaba Cloud OSS RRSA

If you wish to use OSS RRSA instead of passing in an `accessKey` and `secretKey`,  you need to perform the following actions:

- Install [pod-identity-webhook](https://www.alibabacloud.com/help/en/ack/product-overview/ack-pod-identity-webhook) in your cluster to automatically inject the OIDC tokens and environment variables.
- Add the label `pod-identity.alibabacloud.com/injection: 'on'` to the target workflow namespace.
- Add the annotation `pod-identity.alibabacloud.com/role-name: $your_ram_role_name` to the service account of running workflow.
- Set `useSDKCreds: true` in your target artifact repository cm and remove the secret references to AK/SK.

```yaml

apiVersion: v1
kind: Namespace
metadata:
  name: my-ns
  labels:
    pod-identity.alibabacloud.com/injection: 'on'

---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: my-sa
  namespace: rrsa-demo
  annotations:
    pod-identity.alibabacloud.com/role-name: $your_ram_role_name

---
apiVersion: v1
kind: ConfigMap
metadata:
  # If you want to use this config map by default, name it "artifact-repositories". Otherwise, you can provide a reference to a
  # different config map in `artifactRepositoryRef.configMap`.
  name: artifact-repositories
  annotations:
    # If you want to use a specific key, put that key into this annotation.
    workflows.argoproj.io/default-artifact-repository: default-oss-artifact-repository
data:
  default-oss-artifact-repository: |
    oss:
      endpoint: http://oss-cn-zhangjiakou-internal.aliyuncs.com
      bucket: $mybucket
      useSDKCreds: true
```

## Configuring Azure Blob Storage

Create an Azure Storage account and a container within your account.
You can use the [Azure Portal](https://portal.azure.com), the [CLI](https://docs.microsoft.com/en-us/cli/azure/), or other tools.

You can authenticate Argo to your Azure storage account in multiple ways:

- [Managed Identities](#using-azure-managed-identities)
- [Access Keys](#using-azure-access-keys)
- [Shared Access Signatures (SAS)](#using-azure-shared-access-signatures-sas)

### Using Azure Managed Identities

[Azure Managed Identities](https://docs.microsoft.com/en-us/azure/aks/use-managed-identity) is the preferred method for managing access to Azure resources securely.
You can set `useSDKCreds: true` if a Managed Identity is assigned.
In this case, the `accountKeySecret` is not used and authentication uses [`DefaultAzureCredential`](https://docs.microsoft.com/en-us/azure/developer/go/azure-sdk-authentication).

```yaml
artifacts:
  - name: message
    path: /tmp/message
    azure:
      endpoint: https://mystorageaccountname.blob.core.windows.net
      container: my-container-name
      blob: path/in/container
      # If a managed identity has been assigned to the machines running the
      # workflow (for example, https://docs.microsoft.com/en-us/azure/aks/use-managed-identity)
      # then useSDKCreds should be set to true. The accountKeySecret is not required
      # and will not be used in this case.
      useSDKCreds: true
```

### Using Azure Access Keys

You can also use an [Access Key](https://learn.microsoft.com/en-us/azure/storage/common/storage-account-keys-manage?tabs=azure-portal).

1. Retrieve the blob service endpoint for the storage account:

    ```bash
    az storage account show -n mystorageaccountname --query 'primaryEndpoints.blob' -otsv
    # https://mystorageaccountname.blob.core.windows.net
    ```

2. Retrieve the Access Key for the storage account:

    ```bash
    ACCESS_KEY="$(az storage account keys list -n mystorageaccountname --query '[0].value' -otsv)"
    ```

3. Create a Kubernetes Secret to hold the storage account key:

    ```bash
    kubectl create secret generic my-azure-storage-credentials \
      --from-literal "account-access-key=$ACCESS_KEY"
    ```

4. Configure an `azure` artifact:

    ```yaml
    artifacts:
      - name: message
        path: /tmp/message
        azure:
          endpoint: https://mystorageaccountname.blob.core.windows.net
          container: my-container-name
          blob: path/in/container
          # accountKeySecret is a secret selector.
          # It references the Kubernetes Secret named 'my-azure-storage-credentials'.
          # This secret is expected to have the key 'account-access-key',
          # containing the base64 encoded credentials to the storage account.
          accountKeySecret:
            name: my-azure-storage-credentials
            key: account-access-key
    ```

### Using Azure Shared Access Signatures (SAS)

You can also use a [Shared Access Signature (SAS)](https://learn.microsoft.com/en-us/azure/storage/common/storage-sas-overview?toc=%2Fazure%2Fstorage%2Fblobs%2Ftoc.json&bc=%2Fazure%2Fstorage%2Fblobs%2Fbreadcrumb%2Ftoc.json).

1. Retrieve the blob service endpoint for the storage account:

    ```bash
    az storage account show -n mystorageaccountname --query 'primaryEndpoints.blob' -otsv
    # https://mystorageaccountname.blob.core.windows.net
    ```

2. Generate a Shared Access Signature for the storage account:

    ```bash
    SAS_TOKEN="$(az storage container generate-sas --account-name <storage-account> --name <container> --permissions acdlrw --expiry <date-time> --auth-mode key)"
    ```

3. Create a Kubernetes Secret to hold the storage account key:

    ```bash
    kubectl create secret generic my-azure-storage-credentials \
      --from-literal "shared-access-key=$SAS_TOKEN"
    ```

4. Configure an `azure` artifact:

    ```yaml
    artifacts:
      - name: message
        path: /tmp/message
        azure:
          endpoint: https://mystorageaccountname.blob.core.windows.net
          container: my-container-name
          blob: path/in/container
          # accountKeySecret is a secret selector.
          # It references the Kubernetes Secret named 'my-azure-storage-credentials'.
          # This secret is expected to have the key 'shared-access-key',
          # containing the base64 encoded shared access signature to the storage account.
          accountKeySecret:
            name: my-azure-storage-credentials
            key: shared-access-key
    ```

## Configure the Default Artifact Repository

In order for Argo to use your artifact repository, you can configure it as the
default repository. Edit the workflow-controller config map with the correct
endpoint and access/secret keys for your repository.

The key format (`keyFormat`, `blobNameFormat` for Azure, `pathFormat` for HDFS) can reference workflow variables.
If you don't set one, artifacts are stored under `{{workflow.name}}/{{node.taskName}}`.
For S3, a `keyPrefix` you set goes in front of this default.
`keyPrefix` is deprecated, so use `keyFormat` instead.
For Artifactory, the key always starts with the repository URL.
`{{node.taskName}}` names the attempt: for pod templates it is the pod name, the same value as `{{pod.name}}`, so each attempt gets its own key.
A key format that uses `{{node.taskName}}` needs a v4.2 or later controller.
An earlier controller can't resolve `{{node.taskName}}`, so it doesn't create a pod that stores logs or artifacts under that key format, and the node errors with `failed to resolve {{node.taskName}}`.
If you might roll the controller back to an earlier version, don't use it in any key format, whether in the `workflow-controller-configmap` or in a namespace's `artifact-repositories` configmap.

### S3 compatible artifact repository bucket (such as AWS, GCS, MinIO, and Alibaba Cloud OSS)

Use the `endpoint` corresponding to your provider:

- AWS: `s3.amazonaws.com`
- GCS: `storage.googleapis.com`
- MinIO: `my-minio-endpoint.default:9000`
- Alibaba Cloud OSS: `oss-cn-hangzhou-zmf.aliyuncs.com`

The `key` is name of the object in the `bucket` The `accessKeySecret` and
`secretKeySecret` are secret selectors that reference the specified kubernetes
secret. The secret is expected to have the keys `accessKey` and `secretKey`,
containing the `base64` encoded credentials to the bucket.

For AWS, the `accessKeySecret` and `secretKeySecret` correspond to
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` respectively.

EC2 provides a meta-data API via which applications using the AWS SDK may assume
IAM roles associated with the instance. If you are running argo on EC2 and the
instance role allows access to your S3 bucket, you can configure the workflow
step pods to assume the role. To do so, simply omit the `accessKeySecret` and
`secretKeySecret` fields.

For GCS, the `accessKeySecret` and `secretKeySecret` for S3 compatible access
can be obtained from the GCP Console. Note that S3 compatible access is on a per
project rather than per bucket basis.

- Navigate to Storage > Settings
  (<https://console.cloud.google.com/storage/settings>).
- Enable interoperability access if needed.
- Create a new key if needed.

For MinIO, the `accessKeySecret` and `secretKeySecret` naturally correspond the
`AccessKey` and `SecretKey`.

For Alibaba Cloud OSS, the `accessKeySecret` and `secretKeySecret` corresponds to
`accessKeyID` `and accessKeySecret` respectively.

Example:

```bash
$ kubectl edit configmap workflow-controller-configmap -n argo  # assumes argo was installed in the argo namespace
...
data:
  artifactRepository: |
    s3:
      bucket: my-bucket
      keyFormat: prefix/in/bucket     #optional
      endpoint: my-minio-endpoint.default:9000        #AWS => s3.amazonaws.com; GCS => storage.googleapis.com
      insecure: true                  #omit for S3/GCS. Needed when minio runs without TLS
      accessKeySecret:                #omit if accessing via AWS IAM
        name: my-minio-cred
        key: accessKey
      secretKeySecret:                #omit if accessing via AWS IAM
        name: my-minio-cred
        key: secretKey
      useSDKCreds: true               #tells argo to use AWS SDK's default provider chain, enable for things like IRSA support
      addressingStyle: "virtual-hosted" #optional; "" (auto-detect, default), "path", or "virtual-hosted". Set for providers that only support virtual-hosted-style addressing
```

The secrets are retrieved from the namespace you use to run your workflows. Note
that you can specify a `keyFormat`.

Some S3-compatible providers only support virtual-hosted-style bucket addressing
and reject path-style requests. If you hit addressing errors, set `addressingStyle`
to `virtual-hosted` (or `path` to force path-style). The default `""` lets the
client auto-detect.

### Google Cloud Storage (GCS)

Argo also can use native GCS APIs to access a Google Cloud Storage bucket.

`serviceAccountKeySecret` references to a Kubernetes secret which stores a Google Cloud
service account key to access the bucket.

Example:

```bash
$ kubectl edit configmap workflow-controller-configmap -n argo  # assumes argo was installed in the argo namespace
...
data:
  artifactRepository: |
    gcs:
      bucket: my-bucket
      keyFormat: prefix/in/bucket/{{workflow.name}}/{{node.taskName}}     #it should reference workflow variables, such as "{{workflow.name}}/{{node.taskName}}"
      serviceAccountKeySecret:
        name: my-gcs-credentials
        key: serviceAccountKey
```

### Azure Blob Storage

Argo can use native Azure APIs to access a Azure Blob Storage container.

`accountKeySecret` references to a Kubernetes secret which stores an Azure Blob
Storage account shared key to access the container.

Example:

```bash
$ kubectl edit configmap workflow-controller-configmap -n argo  # assumes argo was installed in the argo namespace
...
data:
  artifactRepository: |
    azure:
      container: my-container
      blobNameFormat: prefix/in/container/{{workflow.name}}/{{node.taskName}}     #it should reference workflow variables, such as "{{workflow.name}}/{{node.taskName}}"
      accountKeySecret:
        name: my-azure-storage-credentials
        key: account-access-key
```

## Accessing Non-Default Artifact Repositories

This section shows how to access artifacts from non-default artifact
repositories.

The `endpoint`, `accessKeySecret` and `secretKeySecret` are the same as for
configuring the default artifact repository described previously.

```yaml
  templates:
  - name: artifact-example
    inputs:
      artifacts:
      - name: my-input-artifact
        path: /my-input-artifact
        s3:
          endpoint: s3.amazonaws.com
          bucket: my-aws-bucket-name
          key: path/in/bucket/my-input-artifact.tgz
          accessKeySecret:
            name: my-aws-s3-credentials
            key: accessKey
          secretKeySecret:
            name: my-aws-s3-credentials
            key: secretKey
    outputs:
      artifacts:
      - name: my-output-artifact
        path: /my-output-artifact
        s3:
          endpoint: storage.googleapis.com
          bucket: my-gcs-bucket-name
          # NOTE that, by default, all output artifacts are automatically tarred and
          # gzipped before saving. So as a best practice, .tgz or .tar.gz
          # should be incorporated into the key name so the resulting file
          # has an accurate file extension.
          key: path/in/bucket/my-output-artifact.tgz
          accessKeySecret:
            name: my-gcs-s3-credentials
            key: accessKey
          secretKeySecret:
            name: my-gcs-s3-credentials
            key: secretKey
          region: my-GCS-storage-bucket-region
    container:
      image: debian:latest
      command: [sh, -c]
      args: ["cp -r /my-input-artifact /my-output-artifact"]
```

## Using Artifact Plugins

> v4.0 and after

Argo Workflows supports extensible artifact drivers through a plugin system.
Artifact plugins allow you to integrate with alternative storage solutions or implement specialized artifact handling logic.

### What are Artifact Plugins?

Artifact plugins are containerized extensions that implement the artifact driver interface via GRPC.
They run as sidecars and init containers alongside your workflow pods to handle artifact operations.
Each plugin is distributed as a Docker image that contains all necessary dependencies.

### Plugin Configuration

To use artifact plugins, you must configure them in three places:

1. **System Configuration**: Register available plugins in the workflow controller ConfigMap.
1. **Argo Server Configuration**: Add available plugins as sidecars in the argo-server Deployment.
1. **Workflow Usage**: Reference plugins in your workflow artifact definitions

#### System Configuration

Plugins must be registered in the workflow controller ConfigMap under the [`artifactDrivers`](workflow-controller-configmap.md#artifactdriver) section.
This allows the system administrator to control which plugins are available and their versions.

See the [Workflow Controller ConfigMap documentation](workflow-controller-configmap.md#artifactdriver) for detailed configuration of the `artifactDrivers` field.

Example workflow controller ConfigMap configuration:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: workflow-controller-configmap
data:
  artifactDrivers: |
    - name: my-custom-plugin
      image: quay.io/myorg/my-artifact-plugin:v1.0.0
    - name: another-plugin
      image: docker.io/myorg/another-plugin:v2.1.0
```

#### Argo Server Configuration

Plugins must be added as sidecars in the argo-server Deployment.
Each plugin sidecar communicates with the argo-server container via a Unix socket on a shared volume.

The plugin sidecar receives the socket path as its first and only command-line argument.
Both the plugin sidecar and the main argo-server container must mount a shared volume at the same location to enable socket communication.
The socket must be located at `/tmp/artifact-plugins/{plugin-name}/socket` where `{plugin-name}` matches the plugin name configured in the workflow controller ConfigMap.

Example configuration for adding two plugin sidecars to argo-server:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: argo-server
spec:
  template:
    spec:
      containers:
        - name: argo-server
          image: quay.io/argoproj/argocli:latest
          volumeMounts:
            - name: my-custom-plugin
              mountPath: /tmp/artifact-plugins/my-custom-plugin
            - name: another-plugin
              mountPath: /tmp/artifact-plugins/another-plugin
        - name: my-custom-plugin-artifact-driver
          image: quay.io/myorg/my-artifact-plugin:v1.0.0
          args:
            - /tmp/artifact-plugins/my-custom-plugin/socket
          volumeMounts:
            - name: my-custom-plugin
              mountPath: /tmp/artifact-plugins/my-custom-plugin
        - name: another-plugin-artifact-driver
          image: docker.io/myorg/another-plugin:v2.1.0
          args:
            - /tmp/artifact-plugins/another-plugin/socket
          volumeMounts:
            - name: another-plugin
              mountPath: /tmp/artifact-plugins/another-plugin
      volumes:
        - name: my-custom-plugin
          emptyDir: {}
        - name: another-plugin
          emptyDir: {}
```

Key requirements for the configuration:

- Each plugin requires its own dedicated volume and mount path at `/tmp/artifact-plugins/{plugin-name}`.
- The socket path must be `/tmp/artifact-plugins/{plugin-name}/socket` where `{plugin-name}` exactly matches the `name` field in the workflow controller's `artifactDrivers` configuration.
- Both the argo-server container and the plugin sidecar must mount the same volume at the same path.
- The socket file name must be `socket` (not arbitrary) to match what the code expects.
- Use `emptyDir` volumes as they provide efficient shared storage for Unix sockets.

#### Workflow Usage

Once registered, you can use plugins in your workflows by specifying the `plugin` field in artifact definitions:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Workflow
spec:
  templates:
  - name: plugin-example
    inputs:
      artifacts:
      - name: my-input
        path: /tmp/input
        plugin:
          name: my-custom-plugin
          configuration: |
            endpoint: https://my-storage.example.com
            bucket: my-bucket
            credentials:
              username: myuser
              password: mypass
          key: path/to/my-artifact
    outputs:
      artifacts:
      - name: my-output
        path: /tmp/output
        plugin:
          name: my-custom-plugin
          configuration: |
            endpoint: https://my-storage.example.com
            bucket: my-bucket
            credentials:
              username: myuser
              password: mypass
          key: path/to/output-artifact
```

You can configure a plugin as the [default artifact repository](#configure-the-default-artifact-repository) for system-wide plugin configuration.
This also allows you to use [key only artifacts](key-only-artifacts.md) just a with any other artifact store.

### Plugin Parameters

The `plugin` artifact type supports the following parameters:

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `name` | `string` | Yes | The name of the plugin as configured in `artifactDrivers` |
| `configuration` | `string` | Yes | Plugin-specific configuration passed to the plugin as-is |
| `key` | `string` | Yes | The path/key where the artifact is stored in the plugin's storage system, how this is used is plugin specific |
| `connectionTimeoutSeconds` | `int32` | No | Timeout for GRPC client connection once image has started (default: 5 seconds) |

#### Configuration Format

The `configuration` field is a free-form string that gets passed directly to the plugin.
While plugins can use any format, YAML is strongly recommended for consistency and readability.
Each plugin defines its own configuration schema - consult the plugin's documentation for specific requirements.

### Available Plugins

Plugins are developed and maintained separately from Argo Workflows core.
Check the plugin's documentation for instructions, configuration options, and usage examples.

For developers wanting to create their own artifact plugins, see the [Artifact Plugin Development Guide](artifact-plugin.md).

## Artifact Streaming

With artifact streaming, artifacts don't need to be saved to disk first. Artifact streaming is only supported in the following
artifact drivers: S3, Azure Blob, HTTP, Artifactory, OSS, and Plugin (v4.0+).

Without artifact streaming, when a user would click the button to download an artifact in the UI, the artifact would need to be written to the Argo Server's disk first before downloading.
If many users tried to download simultaneously, they would take up disk space and fail the download.
