param([string]$Work)
Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'
$source = [IO.File]::ReadAllText((Join-Path $PSScriptRoot '../Sync-Codex.ps1'))
$tokens = $errors = $null
$ast = [Management.Automation.Language.Parser]::ParseInput($source, [ref]$tokens, [ref]$errors)
if ($errors.Count) { throw $errors[0] }
foreach ($fn in $ast.FindAll({param($node) $node -is [Management.Automation.Language.FunctionDefinitionAst]}, $false)) {
    . ([scriptblock]::Create($fn.Extent.Text))
}

$model = [pscustomobject]@{id='demo'; default_reasoning=''; supported_reasoning_levels=@('low','medium')}
$config = [pscustomobject]@{models=@($model); default_model='demo'; api_base_url='http://localhost/v1'}
$path = Join-Path $Work 'portal-models.json'
$first = Build-Catalog $config $Work ''
$toml = Build-Config '' $config $path 'test-only' ''
if ($toml -match 'model_reasoning_effort' -or (Get-Field ($first | ConvertFrom-Json).models[0] 'default_reasoning_level')) {
    throw 'A missing native default must not cause a guessed effort'
}

# Reproduce a catalog written by the old script, then sync without a cache.
$old = $first | ConvertFrom-Json
Set-Field $old.models[0] 'default_reasoning_level' $null
[IO.File]::WriteAllText($path, (ConvertTo-Json -InputObject $old -Depth 20))
Set-Field $model 'native_default_reasoning' 'medium'
$repaired = Build-Catalog $config $Work $toml
if (($repaired | ConvertFrom-Json).models[0].default_reasoning_level -cne 'medium') { throw 'Empty legacy default not restored' }
[IO.File]::WriteAllText($path, $repaired)
if ((Build-Catalog $config $Work $toml) -cne $repaired) { throw 'Repeated sync changed the catalog' }

# A native default and an existing user selection may both exceed the cap.
$cache = $repaired | ConvertFrom-Json
$cache.models[0].default_reasoning_level = 'high'
[IO.File]::WriteAllText((Join-Path $Work 'models_cache.json'), (ConvertTo-Json -InputObject $cache -Depth 20))
$choice = 'model_reasoning_effort = "xhigh" # user'
$kept = Build-Config $choice $config $path 'test-only' ''
$entry = (Build-Catalog $config $Work $kept | ConvertFrom-Json).models[0]
if (-not $kept.Contains($choice) -or $entry.default_reasoning_level -cne 'high') { throw 'Native or user effort switched' }
if (($entry.supported_reasoning_levels.effort -join ',') -cne 'low,medium') { throw 'Menu changed' }
if ((Build-Config $kept $config $path 'test-only' '') -cne $kept) { throw 'Repeated sync changed TOML' }
$none = Build-Config 'model_reasoning_effort = "none"' $config $path 'test-only' ''
if ((Root-String $none 'model_reasoning_effort') -cne 'none') { throw 'A deliberate none was overwritten' }

$model.default_reasoning = 'low'
$forced = Build-Config $kept $config $path 'test-only' ''
$entry = (Build-Catalog $config $Work $forced | ConvertFrom-Json).models[0]
if ((Root-String $forced 'model_reasoning_effort') -cne 'low' -or $entry.default_reasoning_level -cne 'low') {
    throw 'Explicit override was not applied'
}
$model.default_reasoning = 'high'
$rejected = $false
try { $null = Build-Catalog $config $Work $forced } catch { $rejected = $true }
if (-not $rejected) { throw 'An invalid explicit override was accepted' }
