<#
.SYNOPSIS
Checks prerequisites; add -Deploy to build and deploy the GTM MCP service.
#>
[CmdletBinding()]
param(
    [string]$ProjectId = 'w2m-private-gpt',
    [string]$Region = 'europe-west1',
    [string]$Service = 'gtm-mcp',
    [string]$Repository = 'gtm-mcp',
    [string]$BaseUrl,
    [switch]$Deploy
)
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

function Invoke-Gcloud {
    param([string[]]$Arguments)
    $result = & gcloud @Arguments
    if ($LASTEXITCODE -ne 0) { throw "gcloud failed: $($Arguments[0..1] -join ' ')" }
    return $result
}

if (-not (Get-Command gcloud -ErrorAction SilentlyContinue)) {
    throw 'Install Google Cloud CLI and run gcloud auth login before using this script.'
}
$runtimeAccount = "gtm-mcp-runtime@$ProjectId.iam.gserviceaccount.com"
$image = "$Region-docker.pkg.dev/$ProjectId/$Repository/server:$(Get-Date -Format yyyyMMddHHmmss)"
$root = Split-Path $PSScriptRoot -Parent

# Read metadata only. Never fetch or print secret payloads.
Invoke-Gcloud -Arguments @('projects', 'describe', $ProjectId, '--format=value(projectId)') | Out-Null
Invoke-Gcloud -Arguments @('firestore', 'databases', 'describe', '--database=(default)', "--project=$ProjectId", '--format=value(type)') |
    ForEach-Object { if ($_ -ne 'FIRESTORE_NATIVE') { throw 'The default database must use Firestore Native Mode.' } }
Invoke-Gcloud -Arguments @('iam', 'service-accounts', 'describe', $runtimeAccount, "--project=$ProjectId", '--format=value(email)') | Out-Null
Invoke-Gcloud -Arguments @('artifacts', 'repositories', 'describe', $Repository, "--location=$Region", "--project=$ProjectId", '--format=value(name)') | Out-Null
$secretBindings = foreach ($name in @('GTM_GOOGLE_CLIENT_ID', 'GTM_GOOGLE_CLIENT_SECRET', 'GTM_TOKEN_ENCRYPTION_KEY')) {
    $version = Invoke-Gcloud -Arguments @('secrets', 'versions', 'describe', 'latest', "--secret=$name", "--project=$ProjectId", '--format=value(name)')
    $state = Invoke-Gcloud -Arguments @('secrets', 'versions', 'describe', 'latest', "--secret=$name", "--project=$ProjectId", '--format=value(state)')
    if ($state -ne 'ENABLED') { throw "Secret $name has no enabled latest version." }
    $envName = switch ($name) {
        'GTM_GOOGLE_CLIENT_ID' { 'GOOGLE_CLIENT_ID' }
        'GTM_GOOGLE_CLIENT_SECRET' { 'GOOGLE_CLIENT_SECRET' }
        'GTM_TOKEN_ENCRYPTION_KEY' { 'TOKEN_ENCRYPTION_KEY' }
    }
    "$envName=${name}:$(($version -split '/')[-1])"
}
Write-Host "Target: $ProjectId / $Region / $Service"
Write-Host "Runtime identity: $runtimeAccount"
Write-Host 'Storage: default Firestore database, encrypted gtm_auth_* collections'
if (-not $Deploy) {
    Write-Host 'Metadata checks passed. Runtime IAM access and OAuth still require live verification.'
    Write-Host 'Add -Deploy to submit the image build and deploy.'
    return
}

# The bootstrap origin cannot complete OAuth. Replace it with the assigned
# Cloud Run URL immediately after the first deployment.
if (-not $BaseUrl) { $BaseUrl = 'https://setup.invalid' }
$origin = [uri]$BaseUrl
if ($origin.Scheme -ne 'https' -or $origin.AbsolutePath -ne '/' -or $origin.Query -or $origin.Fragment -or $origin.UserInfo) {
    throw 'BaseUrl must be an HTTPS origin without a path, query, credentials, or fragment.'
}
$BaseUrl = $BaseUrl.TrimEnd('/')
Invoke-Gcloud -Arguments @('builds', 'submit', $root, "--project=$ProjectId", "--region=$Region", "--tag=$image", "--ignore-file=$root/.gcloudignore", '--quiet')
$environment = "BASE_URL=$BaseUrl,TOKEN_STORE_BACKEND=firestore,FIRESTORE_PROJECT_ID=$ProjectId,MCP_STATELESS_HTTP=true"
Invoke-Gcloud -Arguments @('run', 'deploy', $Service, "--project=$ProjectId", "--region=$Region", "--image=$image",
    "--service-account=$runtimeAccount", '--port=8080', '--memory=512Mi', '--cpu=1', '--concurrency=20',
    '--min-instances=0', '--max-instances=3', '--timeout=3600', '--ingress=all', '--allow-unauthenticated',
    "--set-env-vars=$environment", "--set-secrets=$($secretBindings -join ',')", '--quiet')
$serviceUrl = Invoke-Gcloud -Arguments @('run', 'services', 'describe', $Service, "--project=$ProjectId", "--region=$Region", '--format=value(status.url)')
if ($BaseUrl -eq 'https://setup.invalid') {
    $BaseUrl = $serviceUrl
    Invoke-Gcloud -Arguments @('run', 'services', 'update', $Service, "--project=$ProjectId", "--region=$Region", "--update-env-vars=BASE_URL=$BaseUrl", '--quiet')
}
$health = Invoke-RestMethod -Uri "$serviceUrl/health"
if ($health.status -ne 'healthy') { throw 'Unexpected health response.' }
Write-Host "MCP endpoint: $BaseUrl"
Write-Host "Google OAuth redirect URI: $BaseUrl/oauth/callback"
Write-Host 'Register that callback on the Google OAuth web client, then sign in and verify GTM reads.'
