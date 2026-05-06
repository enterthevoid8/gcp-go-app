#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────────────────────
# GCP Infrastructure Setup — Go Platform
# Usage: GCP_PROJECT_ID=my-project ./scripts/setup-gcp.sh
# ─────────────────────────────────────────────────────────────────────────────
set -euo pipefail

PROJECT_ID="${GCP_PROJECT_ID:?GCP_PROJECT_ID must be set}"
REGION="${GCP_REGION:-us-central1}"
SERVICE_NAME="gcp-go-platform"
SA_NAME="go-platform-sa"
SA_EMAIL="${SA_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"

echo "🚀 Setting up GCP infrastructure"
echo "   Project: ${PROJECT_ID} | Region: ${REGION}"

# ── Enable APIs ───────────────────────────────────────────────────────────────
echo "📡 Enabling APIs..."
gcloud services enable \
  run.googleapis.com sqladmin.googleapis.com redis.googleapis.com \
  pubsub.googleapis.com cloudtasks.googleapis.com secretmanager.googleapis.com \
  logging.googleapis.com monitoring.googleapis.com cloudtrace.googleapis.com \
  cloudprofiler.googleapis.com clouderrorreporting.googleapis.com \
  storage.googleapis.com bigquery.googleapis.com vision.googleapis.com \
  translate.googleapis.com cloudkms.googleapis.com firebase.googleapis.com \
  cloudbuild.googleapis.com artifactregistry.googleapis.com \
  --project="${PROJECT_ID}"
echo "✅ APIs enabled"

# ── Service Account + IAM ─────────────────────────────────────────────────────
echo "🔑 Creating service account..."
gcloud iam service-accounts create "${SA_NAME}" \
  --display-name="Go Platform SA" --project="${PROJECT_ID}" 2>/dev/null || true

for ROLE in \
  roles/cloudsql.client roles/datastore.user roles/storage.objectAdmin \
  roles/pubsub.publisher roles/pubsub.subscriber roles/cloudtasks.enqueuer \
  roles/secretmanager.secretAccessor roles/logging.logWriter \
  roles/monitoring.metricWriter roles/cloudtrace.agent \
  roles/cloudprofiler.agent roles/errorreporting.writer \
  roles/bigquery.dataEditor roles/bigquery.jobUser \
  roles/cloudkms.cryptoKeyEncrypterDecrypter \
  roles/iam.serviceAccountTokenCreator; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${SA_EMAIL}" --role="${ROLE}" --quiet
done
echo "✅ Service account ready"

# ── Cloud SQL ─────────────────────────────────────────────────────────────────
echo "🗄️  Creating Cloud SQL (PostgreSQL 16)..."
gcloud sql instances create "go-platform-db" \
  --database-version=POSTGRES_16 --tier=db-g1-small \
  --region="${REGION}" --no-assign-ip --enable-private-ip \
  --network=default --storage-type=SSD --storage-size=10GB \
  --storage-auto-increase --deletion-protection \
  --project="${PROJECT_ID}" 2>/dev/null || true
gcloud sql databases create gcp_platform \
  --instance="go-platform-db" --project="${PROJECT_ID}" 2>/dev/null || true
gcloud sql users create "${SA_EMAIL}" --instance="go-platform-db" \
  --type=CLOUD_IAM_SERVICE_ACCOUNT --project="${PROJECT_ID}" 2>/dev/null || true
echo "✅ Cloud SQL ready"

# ── Memorystore ───────────────────────────────────────────────────────────────
echo "📦 Creating Memorystore Redis..."
gcloud redis instances create "go-platform-redis" \
  --size=1 --region="${REGION}" --redis-version=REDIS_7_0 \
  --tier=STANDARD_HA --network=default --enable-auth \
  --project="${PROJECT_ID}" 2>/dev/null || true
echo "✅ Memorystore ready"

# ── Cloud Storage ─────────────────────────────────────────────────────────────
echo "🪣 Creating Storage buckets..."
for BUCKET in "${PROJECT_ID}-uploads" "${PROJECT_ID}-public" "${PROJECT_ID}-exports"; do
  gsutil mb -p "${PROJECT_ID}" -c STANDARD -l "${REGION}" "gs://${BUCKET}" 2>/dev/null || true
done
echo "✅ Buckets ready"

# ── Pub/Sub ───────────────────────────────────────────────────────────────────
echo "📨 Creating Pub/Sub topics..."
for TOPIC in content-events analytics-events notifications; do
  gcloud pubsub topics create "${TOPIC}" --message-retention-duration=7d \
    --project="${PROJECT_ID}" 2>/dev/null || true
  gcloud pubsub topics create "${TOPIC}-dead-letter" \
    --project="${PROJECT_ID}" 2>/dev/null || true
  gcloud pubsub subscriptions create "${TOPIC}-sub" \
    --topic="${TOPIC}" --ack-deadline=60 --message-retention-duration=7d \
    --dead-letter-topic="${TOPIC}-dead-letter" --max-delivery-attempts=5 \
    --project="${PROJECT_ID}" 2>/dev/null || true
done
echo "✅ Pub/Sub ready"

# ── Cloud Tasks ───────────────────────────────────────────────────────────────
echo "⚙️  Creating Cloud Tasks queue..."
gcloud tasks queues create content-processing \
  --location="${REGION}" --max-dispatches-per-second=100 \
  --max-concurrent-dispatches=100 --max-attempts=5 \
  --project="${PROJECT_ID}" 2>/dev/null || true
echo "✅ Cloud Tasks ready"

# ── BigQuery ──────────────────────────────────────────────────────────────────
echo "📊 Creating BigQuery dataset..."
bq --project_id="${PROJECT_ID}" mk --dataset --location=US \
  go_platform_analytics 2>/dev/null || true
echo "✅ BigQuery ready"

# ── Cloud KMS ─────────────────────────────────────────────────────────────────
echo "🔐 Creating KMS key ring..."
gcloud kms keyrings create go-platform-keyring \
  --location=global --project="${PROJECT_ID}" 2>/dev/null || true
gcloud kms keys create data-encryption-key \
  --keyring=go-platform-keyring --location=global --purpose=encryption \
  --rotation-period=90d --project="${PROJECT_ID}" 2>/dev/null || true
echo "✅ KMS ready"

# ── Secret Manager ────────────────────────────────────────────────────────────
echo "🔒 Creating Secret Manager secrets..."
for SECRET in db-password redis-password; do
  gcloud secrets create "${SECRET}" --replication-policy=automatic \
    --project="${PROJECT_ID}" 2>/dev/null || true
done
echo "✅ Secrets created (populate them manually)"

# ── Artifact Registry ─────────────────────────────────────────────────────────
echo "📦 Creating Artifact Registry..."
gcloud artifacts repositories create "${SERVICE_NAME}" \
  --repository-format=docker --location="${REGION}" \
  --project="${PROJECT_ID}" 2>/dev/null || true
echo "✅ Artifact Registry ready"

echo ""
echo "✅ Infrastructure setup complete!"
echo ""
echo "📋 Next steps:"
echo "   1. Populate secrets:"
echo "      echo -n 'your-db-password' | gcloud secrets versions add db-password --data-file=-"
echo "      echo -n 'your-redis-auth'  | gcloud secrets versions add redis-password --data-file=-"
echo ""
echo "   2. Get Redis host:"
echo "      gcloud redis instances describe go-platform-redis --region=${REGION} --format='value(host)'"
echo ""
echo "   3. Deploy:"
echo "      gcloud builds submit --config=cloudbuild.yaml ."
