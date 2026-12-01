# Remote state on Hetzner Object Storage (S3-compatible) with OpenTofu native
# client-side AES-256-GCM encryption for both state and plan files.
#
# Note: Hetzner Object Storage (Ceph RGW) requires skip_s3_checksum = true with
# OpenTofu's AWS SDK v2 S3 backend. Serialise `tofu apply` from a single operator
# or CI workflow until S3 native lockfiles are verified against your bucket.
#
# Initialize with backend credentials supplied via environment / -backend-config:
#   export AWS_ACCESS_KEY_ID="..."
#   export AWS_SECRET_ACCESS_KEY="..."
#   export AWS_ENDPOINT_URL_S3="https://fsn1.your-objectstorage.com"
#   export TF_VAR_state_passphrase="..."
#   tofu init -backend-config="bucket=euroclear-instant-tfstate"
terraform {
  backend "s3" {
    key                         = "prod/terraform.tfstate"
    region                      = "fsn1"
    skip_credentials_validation = true
    skip_metadata_api_check     = true
    skip_region_validation      = true
    skip_requesting_account_id  = true
    skip_s3_checksum            = true
    use_path_style              = true
  }

  encryption {
    key_provider "pbkdf2" "state_key" {
      passphrase = var.state_passphrase
    }

    method "aes_gcm" "state_cipher" {
      keys = key_provider.pbkdf2.state_key
    }

    state {
      method   = method.aes_gcm.state_cipher
      enforced = true
    }

    plan {
      method   = method.aes_gcm.state_cipher
      enforced = true
    }
  }
}
