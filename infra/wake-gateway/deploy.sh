#!/usr/bin/env bash
set -euo pipefail

# ScanDrix Wake-on-Request Gateway Deployment Script
REGION="${AWS_REGION:-ap-southeast-2}"
STACK_NAME="scandrix-wake-gateway"
INSTANCE_ID="${BACKEND_EC2_INSTANCE_ID:-${EC2_INSTANCE_ID:?Set BACKEND_EC2_INSTANCE_ID before running deploy.sh}}"
IP="${EC2_HOST:?Set EC2_HOST before running deploy.sh}"
SQS_URL="${SQS_FIFO_QUEUE_URL:?Set SQS_FIFO_QUEUE_URL before running deploy.sh}"
WEBHOOK_SECRET="${GITHUB_WEBHOOK_SECRET:?Set GITHUB_WEBHOOK_SECRET before running deploy.sh}"

echo "Packaging Lambda zip..."
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$DIR"

zip -q -9 wake-gateway.zip handler.py

echo "Deploying CloudFormation stack: $STACK_NAME in $REGION..."
aws cloudformation deploy \
    --template-file template.yaml \
    --stack-name "$STACK_NAME" \
    --region "$REGION" \
    --capabilities CAPABILITY_NAMED_IAM \
    --parameter-overrides \
        Ec2InstanceId="$INSTANCE_ID" \
        Ec2Host="$IP" \
        SqsFifoQueueUrl="$SQS_URL" \
        GithubWebhookSecret="$WEBHOOK_SECRET"

echo "Updating Lambda code with handler.py..."
aws lambda update-function-code \
    --function-name scandrix-wake-gateway \
    --zip-file fileb://wake-gateway.zip \
    --region "$REGION" > /dev/null

echo "Retrieving public Function URL..."
URL=$(aws lambda get-function-url-config --function-name scandrix-wake-gateway --region "$REGION" --query FunctionUrl --output text)

echo "=========================================================="
echo "SUCCESS! Wake-on-Request Gateway is deployed."
echo "Public Gateway URL: $URL"
echo "Use this URL in GitHub Webhook Settings or frontend proxy."
echo "=========================================================="
