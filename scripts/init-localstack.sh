#!/usr/bin/env bash

set -eo pipefail

echo "==> [LocalStack Init] Initializing ScanDrix mock AWS infrastructure..."

REGIONS=("${AWS_DEFAULT_REGION:-us-east-1}")
if [ "${AWS_DEFAULT_REGION}" != "us-east-1" ]; then
    REGIONS+=("us-east-1")
fi

for REGION in "${REGIONS[@]}"; do
    # 1. Create S3 Storage Bucket for code artifacts & review diffs
    echo "==> [LocalStack Init] Creating S3 bucket in ${REGION}: scandrix-artifacts..."
    awslocal --region "${REGION}" s3 mb "s3://scandrix-artifacts" || true
    awslocal --region "${REGION}" s3api put-bucket-versioning \
        --bucket scandrix-artifacts \
        --versioning-configuration Status=Enabled || true

    echo "==> [LocalStack Init] Creating S3 test bucket in ${REGION}: scandrix-test-bucket..."
    awslocal --region "${REGION}" s3 mb "s3://scandrix-test-bucket" || true
    awslocal --region "${REGION}" s3api put-bucket-versioning \
        --bucket scandrix-test-bucket \
        --versioning-configuration Status=Enabled || true

    # 2. Create Master KMS Key for envelope encryption
    echo "==> [LocalStack Init] Provisioning KMS master key in ${REGION}..."
    KEY_ID=$(awslocal --region "${REGION}" kms create-key \
        --description "ScanDrix Local Envelope Encryption Key" \
        --query "KeyMetadata.KeyId" --output text 2>/dev/null || echo "")

    if [ -n "${KEY_ID}" ] && [ "${KEY_ID}" != "None" ]; then
        awslocal --region "${REGION}" kms create-alias \
            --alias-name "alias/scandrix-master" \
            --target-key-id "${KEY_ID}" || true
        echo "==> [LocalStack Init] KMS Key created in ${REGION}: ${KEY_ID} (alias/scandrix-master)"
    fi

    # 3. Create SQS Review Queues & DLQ
    echo "==> [LocalStack Init] Provisioning SQS queues in ${REGION}..."
    awslocal --region "${REGION}" sqs create-queue --queue-name scandrix-dlq || true
    awslocal --region "${REGION}" sqs create-queue --queue-name scandrix-tasks || true
    awslocal --region "${REGION}" sqs create-queue \
        --queue-name scandrix-webhooks-ingress.fifo \
        --attributes FifoQueue=true,ContentBasedDeduplication=true || true
done

echo "==> [LocalStack Init] ScanDrix mock AWS resources initialized successfully."
