terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
  backend "s3" {
    # bucket + key are passed via -backend-config at init (see deploy.yml)
    region = "us-east-2"
  }
}

provider "aws" {
  region = var.aws_region
}

locals {
  name        = "encounter-builder-api-${var.env}"
  site_origin = var.env == "production" ? "https://encounters.521studios.com" : "https://encounters.${var.env}.521studios.com"
  tags = {
    Project     = "encounter-builder-api"
    Environment = var.env
    ManagedBy   = "terraform"
  }
}

# ─── DynamoDB: encounters single table ───────────────────────────────────────
# Single-table design keyed PK (CAMPAIGN#<game_id>) / SK (ENCOUNTER#<ulid>, …);
# on-demand billing (≈$0 at this traffic). This is the durable store — a
# destroy here is data loss, which is why the deploy's destroy guard matters.
resource "aws_dynamodb_table" "encounters" {
  name         = local.name
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "pk"
  range_key    = "sk"

  attribute {
    name = "pk"
    type = "S"
  }
  attribute {
    name = "sk"
    type = "S"
  }

  # Expired module invites (65f2k): only they carry `ttl`.
  ttl {
    attribute_name = "ttl"
    enabled        = true
  }

  point_in_time_recovery {
    enabled = var.env == "production"
  }

  tags = local.tags
}

# ─── S3: chapter map images (muz0.1) ─────────────────────────────────────────
# The SPA uploads with a presigned POST, and CloudFront serves /maps/* from here.
# The bucket POLICY (the CloudFront OAC read grant) lives in infra-frontend's
# encounter-builder-cf module. Declaring aws_s3_bucket_policy here too would
# mean two owners clobbering each other. Uploads are tagged state=pending until
# the chapter save clears the tag, and lifecycle expires abandoned ones.
resource "aws_s3_bucket" "maps" {
  bucket = "521studios-${var.env}-encounter-builder-maps"
  tags   = local.tags
}

resource "aws_s3_bucket_public_access_block" "maps" {
  bucket                  = aws_s3_bucket.maps.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "maps" {
  bucket = aws_s3_bucket.maps.id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "maps" {
  bucket = aws_s3_bucket.maps.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "maps" {
  bucket = aws_s3_bucket.maps.id
  rule {
    id     = "expire-pending-uploads"
    status = "Enabled"
    filter {
      tag {
        key   = "state"
        value = "pending"
      }
    }
    expiration {
      days = 1
    }
  }
}

# The presigned POST goes from the browser straight to S3, so the SPA origin needs CORS.
resource "aws_s3_bucket_cors_configuration" "maps" {
  bucket = aws_s3_bucket.maps.id
  cors_rule {
    allowed_methods = ["POST"]
    allowed_origins = [local.site_origin]
    allowed_headers = ["*"]
    max_age_seconds = 3000
  }
}

data "aws_iam_policy_document" "maps" {
  statement {
    # PutObject + PutObjectTagging sign the presigned POST (which sets the tag).
    # GetObject backs HeadObject. PutObjectTagging also clears the tag on save.
    # DeleteObject: a deleted module's images go with it.
    actions   = ["s3:PutObject", "s3:PutObjectTagging", "s3:GetObject", "s3:DeleteObject"]
    resources = ["${aws_s3_bucket.maps.arn}/maps/*"]
  }
  statement {
    # Without ListBucket, S3 answers HeadObject on a missing key with 403, not 404,
    # so "not uploaded" would look like an S3 failure. No s3:prefix condition:
    # HeadObject carries no prefix, so one would deny the very call this is for.
    # Deleting a module lists its images with it too.
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.maps.arn]
  }
}

resource "aws_iam_role_policy" "maps" {
  name   = "${local.name}-maps"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.maps.json
}

# ─── IAM ─────────────────────────────────────────────────────────────────────
data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

# 5bgu item 5: the deploy role may only create or change this role under
# 521-infra's runtime boundary (infra lambda-app-deploy-policy module).
resource "aws_iam_role" "lambda" {
  name                 = local.name
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  permissions_boundary = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:policy/${local.name}-runtime-boundary"
  tags                 = local.tags
}

resource "aws_iam_role_policy_attachment" "basic" {
  role       = aws_iam_role.lambda.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

# party-treasure-api's remote state — read its Function URL + ARN so releases can
# be pushed to it (§5b). Same state bucket this env's backend uses.
data "terraform_remote_state" "party_treasure" {
  backend = "s3"
  config = {
    bucket = var.tf_state_bucket
    key    = "party-treasure-api/${var.env}/terraform.tfstate"
    region = "us-east-2"
  }
}

# Let the encounter execution role invoke party-treasure's AWS_IAM Function URL —
# the SigV4 identity party-treasure authorizes the service release by (slice 5a).
data "aws_iam_policy_document" "party_treasure_invoke" {
  statement {
    # Invoking a Lambda Function URL needs BOTH grants — InvokeFunctionUrl AND
    # InvokeFunction — the same pair every CloudFront→Function-URL grant uses
    # (see infra-frontend's *-cf modules). With only InvokeFunctionUrl the SigV4
    # call 403s at the Function URL gate. No FunctionUrlAuthType condition: it
    # only constrains InvokeFunctionUrl, the URL has a single auth type (AWS_IAM),
    # and the grant is already scoped to this one function ARN.
    actions   = ["lambda:InvokeFunctionUrl", "lambda:InvokeFunction"]
    resources = [data.terraform_remote_state.party_treasure.outputs.lambda_function_arn]
  }
}

resource "aws_iam_role_policy" "party_treasure_invoke" {
  name   = "${local.name}-party-treasure-invoke"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.party_treasure_invoke.json
}

# we5k.2.6: EB's own client credentials for the auth service, written by
# 521-auth's client registration (auth-service/<env>/clients/<client_id>).
# Read for the combat push and for MEMBERSHIP (see
# internal/api/config.go). Secrets Manager appends a random 6-char suffix to the ARN.
data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

data "aws_iam_policy_document" "auth_client_secret" {
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = ["arn:aws:secretsmanager:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:secret:auth-service/${var.env}/clients/encounter-builder-${var.env}-??????"]
  }
}

resource "aws_iam_role_policy" "auth_client_secret" {
  name   = "${local.name}-auth-client-secret"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.auth_client_secret.json
}

data "aws_iam_policy_document" "dynamo" {
  statement {
    actions = [
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:DeleteItem",
      "dynamodb:Query",
      # oxgu.1: a module-encounter delete is one transaction with a condition
      # check on every other run's progress (released receipts keep it).
      "dynamodb:ConditionCheckItem",
    ]
    resources = [
      aws_dynamodb_table.encounters.arn,
      "${aws_dynamodb_table.encounters.arn}/index/*",
    ]
  }
}

resource "aws_iam_role_policy" "dynamo" {
  name   = "${local.name}-dynamo"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.dynamo.json
}

# ─── Lambda ──────────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_group" "api" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = 14
  tags              = local.tags
}

resource "aws_lambda_function" "api" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 512
  timeout          = 30

  # Staging's browser test suite has used 80. The "throttled" alarm is in infra (modules/alarms).
  reserved_concurrent_executions = var.env == "production" ? 50 : 80

  environment {
    variables = {
      ENV                   = var.env
      ENCOUNTERS_TABLE      = aws_dynamodb_table.encounters.name
      OIDC_ISSUER           = var.oidc_issuer
      LETS_ROLL_URL         = var.lets_roll_url
      SVC_OIDC_ISSUER       = var.svc_oidc_issuer
      OIDC_AUDIENCE         = var.oidc_audience
      PARTY_TREASURE_URL    = data.terraform_remote_state.party_treasure.outputs.lambda_function_url
      MAPS_BUCKET           = aws_s3_bucket.maps.id
      LETS_ROLL_COMBAT_PUSH = var.lets_roll_combat_push
      MEMBERSHIP            = var.membership
    }
  }

  depends_on = [aws_cloudwatch_log_group.api]
  tags       = local.tags
}

# Function URL is IAM-auth'd and reached only through CloudFront (OAC + SigV4);
# app-level authorization is the JWT the Go code verifies.
resource "aws_lambda_function_url" "api" {
  function_name      = aws_lambda_function.api.function_name
  authorization_type = "AWS_IAM"
}

# NOTE: the two aws_lambda_permission grants that let CloudFront invoke this
# Function URL live in the infra-frontend `encounter-builder-cf` module, NOT
# here — that module owns the distribution, so it scopes each permission with
# `source_arn = <distribution.arn>` (avoiding a confused-deputy grant to any
# distribution/account). Matches the wyrd-cf / pfsrd2-display-cf pattern.
