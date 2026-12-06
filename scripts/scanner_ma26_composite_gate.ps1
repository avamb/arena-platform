# Local-only composite gate for the unfinished scanner exit work.
# Set SCANNER_COMPOSITE_DATABASE_URL to the local PostgreSQL DSN with database
# arena_codex_composite_242. No credentials are embedded or printed.
$ErrorActionPreference = 'Stop'
if (-not $env:SCANNER_COMPOSITE_DATABASE_URL) { throw 'Set SCANNER_COMPOSITE_DATABASE_URL' }
try { $taskUri = [System.Uri]::new($env:SCANNER_COMPOSITE_DATABASE_URL) } catch { throw 'Invalid local DSN' }
if ($taskUri.Scheme -notin @('postgres', 'postgresql') -or
    $taskUri.Host -notin @('localhost', '127.0.0.1', '::1') -or
    $taskUri.Port -ne 45432 -or $taskUri.AbsolutePath -ne '/arena_codex_composite_242' -or
    $taskUri.Query -ne '?sslmode=disable' -or $taskUri.Fragment) {
    throw 'DSN must target local port 45432, arena_codex_composite_242 and sslmode=disable only'
}
$taskBuilder = [System.UriBuilder]::new($taskUri)
$env:PATH = 'C:\Program Files\Go\bin;' + $env:PATH
$env:JWT_SIGNING_SECRET = [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')
Remove-Item Env:SCANNER_GRANT_HISTORY_MIGRATION_TEST,Env:SCANNER_EXIT_PROTOTYPE_TEST,Env:SCANNER_RECEIPTS_MIGRATION_TEST,Env:SCANNER_IDENTITY_MIGRATION_TEST,Env:SCANNER_ORG_LIFECYCLE_TEST,Env:SCANNER_ORPHAN_MIGRATION_TEST -ErrorAction SilentlyContinue
$taskCheckout = 'C:\Projects\arena_new\.claude\worktrees\c4b-server'
$taskResolved = (Resolve-Path -LiteralPath $taskCheckout).ProviderPath
if ($taskResolved -ne $taskCheckout) { throw 'Unexpected server checkout path' }
Set-Location -LiteralPath $taskResolved
$taskHead = (& git.exe rev-parse HEAD 2>$null)
if ($LASTEXITCODE -ne 0 -or -not $taskHead.StartsWith('4e5c7552')) { throw 'Unexpected server checkout HEAD' }
$taskCreated = [System.Collections.Generic.List[string]]::new()
$taskFailures = [System.Collections.Generic.List[string]]::new()
$taskProbePath = Join-Path $env:TEMP ('scanner-composite-probe-' + [guid]::NewGuid().ToString('N') + '.go')
$taskProbeSource = @'
package main
import (
  "context"
  "os"
  "time"
  "github.com/jackc/pgx/v5"
)
func main() {
  ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second); defer cancel()
  c, err := pgx.Connect(ctx, os.Getenv("DATABASE_URL")); if err != nil { os.Exit(1) }
  defer c.Close(context.Background())
  var got string
  if c.QueryRow(ctx, "SELECT challenge::text FROM scanner_composite_probe WHERE id=1").Scan(&got) != nil || got != os.Getenv("SCANNER_COMPOSITE_CHALLENGE") { os.Exit(1) }
}
'@
function Set-TaskDb([string] $taskDbName) {
    $taskBuilder.Path = '/' + $taskDbName
    $env:DATABASE_URL = $taskBuilder.Uri.AbsoluteUri
}
function New-TaskDb([string] $taskDbName) {
    docker exec arena_postgres psql -U arena -d arena -v ON_ERROR_STOP=1 -c "CREATE DATABASE $taskDbName OWNER arena" *> $null
    if ($LASTEXITCODE -ne 0) { throw "Could not create disposable database $taskDbName" }
    $taskCreated.Add($taskDbName)
    Set-TaskDb $taskDbName
    $env:SCANNER_COMPOSITE_CHALLENGE = [guid]::NewGuid().ToString()
    docker exec arena_postgres psql -U arena -d $taskDbName -v ON_ERROR_STOP=1 -c 'CREATE TABLE scanner_composite_probe (id integer PRIMARY KEY, challenge uuid NOT NULL)' *> $null
    if ($LASTEXITCODE -ne 0) { throw "Could not create database probe for $taskDbName" }
    docker exec arena_postgres psql -U arena -d $taskDbName -v ON_ERROR_STOP=1 -c "INSERT INTO scanner_composite_probe VALUES (1,'$env:SCANNER_COMPOSITE_CHALLENGE')" *> $null
    if ($LASTEXITCODE -ne 0) { throw "Could not set database probe for $taskDbName" }
    & go.exe run $taskProbePath *> $null
    if ($LASTEXITCODE -ne 0) { throw "DSN does not reach freshly created database $taskDbName" }
    docker exec arena_postgres psql -U arena -d $taskDbName -v ON_ERROR_STOP=1 -c 'DROP TABLE scanner_composite_probe' *> $null
    if ($LASTEXITCODE -ne 0) { throw "Could not remove database probe for $taskDbName" }
}
function Invoke-TaskStep([string] $taskLabel, [scriptblock] $taskCommand) {
    & $taskCommand
    $taskCode = $LASTEXITCODE
    Write-Host "${taskLabel}:$taskCode"
    if ($taskCode -ne 0) { $taskFailures.Add($taskLabel) }
    return ($taskCode -eq 0)
}
function Invoke-VerifiedGoTest([string] $taskLabel, [string[]] $taskArgs, [string[]] $taskExpected) {
    $taskPassed = @{}
    $taskFailedNames = @{}
    $taskCauses = @{}
    $taskInvalidJson = $false
    & go.exe test -json @taskArgs 2>$null | ForEach-Object {
        try {
            $taskEvent = $_ | ConvertFrom-Json -ErrorAction Stop
            if ($taskEvent.Action -eq 'pass' -and $taskEvent.Test) { $taskPassed[$taskEvent.Test] = $true }
            if ($taskEvent.Action -eq 'fail' -and $taskEvent.Test -match '^Test[A-Za-z0-9_]+$') { $taskFailedNames[$taskEvent.Test] = $true }
            if ($taskEvent.Action -eq 'output' -and $taskEvent.Test -and $taskEvent.Output) {
                $taskLine = [string]$taskEvent.Output
                $taskTop = ([string]$taskEvent.Test -split '/')[0]
                if ($taskLine -match 'scanner mode transition requires verified participant history') { $taskCauses[$taskTop] = 'MODE_GUARD' }
                elseif ($taskLine -match 'freeze staging requires an audited rollback procedure') { $taskCauses[$taskTop] = 'HEAD242_ROLLBACK_GUARD' }
                elseif ($taskLine -match 'versioned exit: status=404') { $taskCauses[$taskTop] = 'VERSIONED_ROUTE_DISABLED' }
                elseif ($taskLine -match 'cross-kind status 404') { $taskCauses[$taskTop] = 'VERSIONED_ROUTE_DISABLED' }
                elseif ($taskLine -match 'dedicated database must be at 0239: version=242') { $taskCauses[$taskTop] = 'REQUIRES_HEAD0239' }
                elseif ($taskLine -match 'expected fail-fast parent lock: <nil>') { $taskCauses[$taskTop] = 'NO_PENDING_MIGRATION_AT_HEAD242' }
                elseif ($taskLine -match 'SQLSTATE\s+([0-9A-Z]{5})') { $taskCauses[$taskTop] = 'SQLSTATE_' + $Matches[1] }
            }
        } catch { $taskInvalidJson = $true }
    }
    $taskCode = $LASTEXITCODE
    $taskMissing = @($taskExpected | Where-Object { -not $taskPassed.ContainsKey($_) })
    if ($taskCode -ne 0 -or $taskInvalidJson -or $taskMissing.Count -gt 0) {
        Write-Host "${taskLabel}:1 (go=$taskCode; missing expected passes=$($taskMissing.Count))"
        foreach ($taskName in @($taskFailedNames.Keys | Sort-Object)) {
            $taskCause = if ($taskCauses.ContainsKey($taskName)) { $taskCauses[$taskName] } else { 'UNCLASSIFIED' }
            Write-Host "FAILED_TEST:${taskName}:$taskCause"
        }
        $taskFailures.Add($taskLabel)
    } else { Write-Host "${taskLabel}:0" }
}
function Test-TaskHead([string] $taskDbName, [int] $taskExpected, [string] $taskLabel) {
    $taskVersion = docker exec arena_postgres psql -U arena -d $taskDbName -At -v ON_ERROR_STOP=1 -c "SELECT version_id::text || ':' || is_applied::text FROM schema_migrations ORDER BY id DESC LIMIT 1"
    if ($LASTEXITCODE -ne 0 -or ([string]$taskVersion).Trim() -ne "${taskExpected}:true") {
        Write-Host "${taskLabel}:1"
        $taskFailures.Add($taskLabel)
        return $false
    }
    Write-Host "${taskLabel}:0"
    return $true
}
try {
    [System.IO.File]::WriteAllText($taskProbePath, $taskProbeSource, [System.Text.UTF8Encoding]::new($false))
    New-TaskDb 'arena_codex_composite_242'
    [void](Invoke-TaskStep 'BUILD242' { & go.exe build ./apps/backend/... *> $null })
    $taskReady = Invoke-TaskStep 'MIG242' { & go.exe run ./apps/backend/cmd/arena-migrate up *> $null }
    if ($taskReady) { $taskReady = Invoke-TaskStep 'SEED242' { & go.exe run ./apps/backend/cmd/arena-seed *> $null } }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_composite_242' 242 'HEAD242_BEFORE_PKG' }
    if ($taskReady) {
        [void](Invoke-TaskStep 'PKG242' { & go.exe test -count=1 -p 1 -tags integration ./apps/backend/internal/platform/scannerapp/... ./apps/backend/internal/platform/httpserver/hscannerapp/... ./apps/backend/internal/platform/httpserver/hmacsscan/... ./apps/backend/internal/platform/salesnotify/... ./apps/backend/internal/platform/scanreport/... ./apps/backend/internal/platform/csvexport/... ./apps/backend/internal/migrations/... ./apps/backend/tests/staticanalysis/... ./apps/backend/cmd/arena-worker/... *> $null })
        if (Test-TaskHead 'arena_codex_composite_242' 242 'HEAD242_BEFORE_HTTP') {
            # Explicit split: migration races -> MIGRATION_RACES239; revision -> REVISION238;
            # receipt rollback -> ROLLBACK237_RACE; device identity -> IDENTITY238_RACE;
            # orphan rollback -> ORPHAN238_ROLLBACK; exit facts -> EXIT_PROTOTYPE.
            # The full-organization comparison stays in HTTP242 because minimal fixture
            # does not cover venues. The route acceptance runs separately and remains required.
            Write-Host 'HTTP242_SPLIT:14 exclusions mapped to dedicated stages; route acceptance remains required'
            Invoke-VerifiedGoTest 'HTTP242' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/platform/httpserver','-run','ScannerApp|OpenAPI|OrgIsolation|WS|SalesNotif|SalesChat|ScanLog|GuestList','-skip','^(TestScannerAppOfflineExitDeviceDeletionKeepsMinimalFacts|TestScannerAppOfflineExitFactAndReplay|TestScannerAppOfflineExitReceiptBlocksRollback|TestScannerAppOfflineExitReceiptFailureRollsBackFact|TestScannerAppOfflineExitReceiptSurvivesJournalCleanup|TestScannerAppOfflineExitRefusalDoesNotChangeState|TestScannerAppOfflineExitRevisionLockBlocksConcurrentUpdate|TestScannerAppOfflineExitRevisionRejectsABAAndTampering|TestScannerAppOfflineExitDeviceIdentityBackfillWaitsForInsert|TestScannerAppOfflineExitRollbackWaitsForUncommittedReceipt|TestScannerAppGrantHistoryMigrationLockCycle|TestScannerAppGrantHistoryMigrationParentRowLock|TestScannerAppOfflineExitV1KeepsOrganizationScope|TestScannerAppOfflineExitV1RejectsWrongBatchAndCrossKindReplay)$') @('TestOpenAPIDocs_ParametersDescription','TestScannerAppMA13_Exit','TestScannerAppGrantScopeRetriesAfterPassOwnerChange','TestScannerAppCopyParticipantRetainedAfterDeviceDeletion','TestScannerAppOfflineExitOrganizationDeletionMatchesPreviousSchema')
            Invoke-VerifiedGoTest 'HTTP_EXIT_ACCEPTANCE' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/platform/httpserver','-run','^TestScannerAppOfflineExitV1(KeepsOrganizationScope|RejectsWrongBatchAndCrossKindReplay)$') @('TestScannerAppOfflineExitV1KeepsOrganizationScope','TestScannerAppOfflineExitV1RejectsWrongBatchAndCrossKindReplay')
        } else { $taskFailures.Add('HTTP242_NOT_RUN'); $taskFailures.Add('HTTP_EXIT_ACCEPTANCE_NOT_RUN') }
    } else { $taskFailures.Add('PKG242_NOT_RUN'); $taskFailures.Add('HTTP242_NOT_RUN'); $taskFailures.Add('HTTP_EXIT_ACCEPTANCE_NOT_RUN') }

    New-TaskDb 'arena_codex_0240_guard'
    $taskReady = Invoke-TaskStep 'MIG240' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 240 *> $null }
    if ($taskReady) {
        $env:SCANNER_GRANT_HISTORY_MIGRATION_TEST = '1'
        Invoke-VerifiedGoTest 'ROLLBACK240' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/migrations','-run','^TestScannerGrantHistory0240DownRejectsUnverifiedHistory$') @('TestScannerGrantHistory0240DownRejectsUnverifiedHistory')
        Remove-Item Env:SCANNER_GRANT_HISTORY_MIGRATION_TEST
    } else { $taskFailures.Add('ROLLBACK240_NOT_RUN') }

    New-TaskDb 'arena_codex_composite_239'
    $taskReady = Invoke-TaskStep 'MIG239' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 239 *> $null }
    if ($taskReady) { $taskReady = Invoke-TaskStep 'SEED239' { & go.exe run ./apps/backend/cmd/arena-seed *> $null } }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_composite_239' 239 'HEAD239' }
    if ($taskReady) {
        Invoke-VerifiedGoTest 'MIGRATION_RACES239' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/platform/httpserver','-run','^TestScannerAppGrantHistoryMigration(LockCycle|ParentRowLock)$') @('TestScannerAppGrantHistoryMigrationLockCycle','TestScannerAppGrantHistoryMigrationLockCycle/organizations','TestScannerAppGrantHistoryMigrationLockCycle/sessions','TestScannerAppGrantHistoryMigrationLockCycle/scanner_devices','TestScannerAppGrantHistoryMigrationLockCycle/scanner_passes','TestScannerAppGrantHistoryMigrationLockCycle/scanner_pass_sessions','TestScannerAppGrantHistoryMigrationParentRowLock','TestScannerAppGrantHistoryMigrationParentRowLock/organizations','TestScannerAppGrantHistoryMigrationParentRowLock/sessions')
        [void](Test-TaskHead 'arena_codex_composite_239' 239 'HEAD239_AFTER_RACES')
    } else { $taskFailures.Add('MIGRATION_RACES239_NOT_RUN') }

    New-TaskDb 'arena_codex_orphan_0238'
    $taskReady = Invoke-TaskStep 'ORPHAN_MIG238' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 238 *> $null }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_orphan_0238' 238 'ORPHAN_HEAD238' }
    if ($taskReady) {
        $env:SCANNER_ORPHAN_MIGRATION_TEST = '1'
        Invoke-VerifiedGoTest 'ORPHAN238_ROLLBACK' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/migrations','-run','^TestScannerDeviceOrphan0238BlocksRollback$') @('TestScannerDeviceOrphan0238BlocksRollback')
        Remove-Item Env:SCANNER_ORPHAN_MIGRATION_TEST
        [void](Test-TaskHead 'arena_codex_orphan_0238' 238 'ORPHAN_HEAD238_AFTER')
    } else { $taskFailures.Add('ORPHAN238_ROLLBACK_NOT_RUN') }

    New-TaskDb 'arena_codex_org_lifecycle_0238'
    $taskReady = Invoke-TaskStep 'ORG_MIG237' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 237 *> $null }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_org_lifecycle_0238' 237 'ORG_HEAD237' }
    if ($taskReady) {
        $env:SCANNER_ORG_LIFECYCLE_TEST = '1'
        Invoke-VerifiedGoTest 'ORG_LIFECYCLE238' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/migrations','-run','^TestScannerOrganizationLifecycle0238MatchesPreviousSchema$') @('TestScannerOrganizationLifecycle0238MatchesPreviousSchema')
        Remove-Item Env:SCANNER_ORG_LIFECYCLE_TEST
        [void](Test-TaskHead 'arena_codex_org_lifecycle_0238' 238 'ORG_HEAD238_AFTER')
    } else { $taskFailures.Add('ORG_LIFECYCLE238_NOT_RUN') }

    New-TaskDb 'arena_codex_identity_0238'
    $taskReady = Invoke-TaskStep 'IDENTITY_MIG237' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 237 *> $null }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_identity_0238' 237 'IDENTITY_HEAD237' }
    if ($taskReady) {
        $env:SCANNER_IDENTITY_MIGRATION_TEST = '1'
        Invoke-VerifiedGoTest 'IDENTITY238_RACE' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/migrations','-run','^TestScannerDeviceIdentity0238BackfillWaitsForInsert$') @('TestScannerDeviceIdentity0238BackfillWaitsForInsert')
        Remove-Item Env:SCANNER_IDENTITY_MIGRATION_TEST
        [void](Test-TaskHead 'arena_codex_identity_0238' 238 'IDENTITY_HEAD238_AFTER_RACE')
    } else { $taskFailures.Add('IDENTITY238_RACE_NOT_RUN') }

    New-TaskDb 'arena_codex_receipts_0237'
    $taskReady = Invoke-TaskStep 'MIG237' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 237 *> $null }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_receipts_0237' 237 'HEAD237' }
    if ($taskReady) {
        $env:SCANNER_RECEIPTS_MIGRATION_TEST = '1'
        Invoke-VerifiedGoTest 'ROLLBACK237_RACE' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/migrations','-run','^TestScannerExitReceipts0237RollbackProtectsFacts$') @('TestScannerExitReceipts0237RollbackProtectsFacts')
        Remove-Item Env:SCANNER_RECEIPTS_MIGRATION_TEST
        [void](Test-TaskHead 'arena_codex_receipts_0237' 237 'HEAD237_AFTER_RACE')
    } else { $taskFailures.Add('ROLLBACK237_RACE_NOT_RUN') }

    New-TaskDb 'arena_codex_exit_proto'
    $taskReady = Invoke-TaskStep 'MIG238' { & go.exe run ./apps/backend/cmd/arena-migrate up-to 238 *> $null }
    if ($taskReady) { $taskReady = Invoke-TaskStep 'SEED238' { & go.exe run ./apps/backend/cmd/arena-seed *> $null } }
    if ($taskReady) { $taskReady = Test-TaskHead 'arena_codex_exit_proto' 238 'HEAD238' }
    if ($taskReady) {
        Invoke-VerifiedGoTest 'REVISION238' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/platform/httpserver','-run','^TestScannerAppOfflineExitRevision(RejectsABAAndTampering|LockBlocksConcurrentUpdate)$|^TestScannerAppExitRevisionRejectsLateTriggerChange$') @('TestScannerAppOfflineExitRevisionRejectsABAAndTampering','TestScannerAppOfflineExitRevisionLockBlocksConcurrentUpdate','TestScannerAppExitRevisionRejectsLateTriggerChange','TestScannerAppExitRevisionRejectsLateTriggerChange/normal_and_no-op_updates','TestScannerAppExitRevisionRejectsLateTriggerChange/late_insert_revision','TestScannerAppExitRevisionRejectsLateTriggerChange/late_mode','TestScannerAppExitRevisionRejectsLateTriggerChange/late_revision')
        $env:SCANNER_EXIT_PROTOTYPE_TEST = '1'
        Invoke-VerifiedGoTest 'EXIT_PROTOTYPE' @('-count=1','-p','1','-tags','integration','./apps/backend/internal/platform/httpserver','-run','^TestScannerAppOfflineExitPrototypeOnIsolatedHead$') @('TestScannerAppOfflineExitPrototypeOnIsolatedHead','TestScannerAppOfflineExitPrototypeOnIsolatedHead/online_MA13_exit_and_re-entry','TestScannerAppOfflineExitPrototypeOnIsolatedHead/offline_refusal_and_replay','TestScannerAppOfflineExitPrototypeOnIsolatedHead/receipt_failure_rolls_back_fact','TestScannerAppOfflineExitPrototypeOnIsolatedHead/receipt_survives_journal_cleanup','TestScannerAppOfflineExitPrototypeOnIsolatedHead/device_deletion_preserves_minimal_facts')
        Remove-Item Env:SCANNER_EXIT_PROTOTYPE_TEST
    } else { $taskFailures.Add('REVISION238_NOT_RUN'); $taskFailures.Add('EXIT_PROTOTYPE_NOT_RUN') }
} finally {
    try {
        foreach ($taskDbName in $taskCreated) {
            try {
                docker exec arena_postgres psql -U arena -d arena -v ON_ERROR_STOP=1 -c "DROP DATABASE $taskDbName WITH (FORCE)" *> $null
                Write-Host "CLEANUP ${taskDbName}:$LASTEXITCODE"
                if ($LASTEXITCODE -ne 0) { $taskFailures.Add("CLEANUP_$taskDbName") }
            } catch {
                Write-Host "CLEANUP ${taskDbName}:1"
                $taskFailures.Add("CLEANUP_$taskDbName")
            }
        }
    } finally {
        Remove-Item -LiteralPath $taskProbePath -Force -ErrorAction SilentlyContinue
        Remove-Item Env:SCANNER_COMPOSITE_CHALLENGE,Env:SCANNER_GRANT_HISTORY_MIGRATION_TEST,Env:SCANNER_EXIT_PROTOTYPE_TEST,Env:SCANNER_RECEIPTS_MIGRATION_TEST,Env:SCANNER_IDENTITY_MIGRATION_TEST,Env:SCANNER_ORG_LIFECYCLE_TEST,Env:SCANNER_ORPHAN_MIGRATION_TEST -ErrorAction SilentlyContinue
    }
}
if ($taskFailures.Count -gt 0) { Write-Host ('FAILED: ' + ($taskFailures -join ', ')); exit 1 }
Write-Host 'COMPOSITE:0'

