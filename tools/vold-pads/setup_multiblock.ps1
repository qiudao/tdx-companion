param(
    [string]$ConfigPath = "C:\new_tdx\vold_pads_config.json",
    [string]$TdxRoot    = "C:\new_tdx\T0002"
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$gbk = [System.Text.Encoding]::GetEncoding('gbk')

$cfg = Get-Content -Path $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$blkDir   = Join-Path $TdxRoot 'blocknew'
$padDir   = Join-Path $TdxRoot 'pad'
$markPath = Join-Path $TdxRoot 'mark.dat'

# 1. Parse [TIPWORD] from mark.dat -> tag -> list of 7-char TDX keys
$tagMap = @{}
if (Test-Path $markPath) {
    $txt = $gbk.GetString([IO.File]::ReadAllBytes($markPath))
    $inW = $false
    foreach ($line in ($txt -split "`r?`n")) {
        if ($line -eq '[TIPWORD]') { $inW = $true; continue }
        if ($line -match '^\[') { $inW = $false; continue }
        if ($inW -and $line -match '^(\d{8})=(.+)$') {
            $k7 = $Matches[1].Substring(1)
            $tag = $Matches[2].Trim()
            if ($tag) {
                if (-not $tagMap.ContainsKey($tag)) { $tagMap[$tag] = New-Object System.Collections.Generic.List[string] }
                if (-not $tagMap[$tag].Contains($k7)) { $tagMap[$tag].Add($k7) }
            }
        }
    }
}

function Merge-Tags([string[]]$tags) {
    $res = New-Object System.Collections.Generic.List[string]
    foreach ($t in $tags) {
        if ($tagMap.ContainsKey($t)) {
            foreach ($k in $tagMap[$t]) {
                if (-not $res.Contains($k)) { $res.Add($k) }
            }
        }
    }
    return $res
}

$cfgPath = Join-Path $blkDir 'blocknew.cfg'
if ((Test-Path $cfgPath) -and -not (Test-Path "$cfgPath.orig_bak")) {
    Copy-Item $cfgPath "$cfgPath.orig_bak" -Force
}

$ms = New-Object System.IO.MemoryStream
$blocks = @($cfg.custom_blocks_from_mark)
$idx = 0
foreach ($b in $blocks) {
    $keys = Merge-Tags @($b.tags)
    $blkFile = Join-Path $blkDir ($b.code + '.blk')
    $content = if ($keys.Count -gt 0) { ($keys -join "`r`n") + "`r`n" } else { "" }
    [IO.File]::WriteAllText($blkFile, $content, [System.Text.Encoding]::ASCII)

    $rec = New-Object byte[] 120
    $nb = $gbk.GetBytes($b.name)
    [Array]::Copy($nb, 0, $rec, 0, [Math]::Min($nb.Length, 49))
    $cb = [System.Text.Encoding]::ASCII.GetBytes($b.code)
    [Array]::Copy($cb, 0, $rec, 50, [Math]::Min($cb.Length, 69))
    $ms.Write($rec, 0, 120)
    Write-Output ("Block[{0}] {1} ({2}.blk): {3} stocks" -f $idx, $b.name, $b.code, $keys.Count)
    $idx++
}
[IO.File]::WriteAllBytes($cfgPath, $ms.ToArray())
Write-Output ("Wrote blocknew.cfg: {0} bytes" -f $ms.Length)

function Build-MultiBlockSP([string]$padName, [int]$cmdNum, [int]$userFlag) {
    $sb = New-Object System.Text.StringBuilder
    [void]$sb.AppendLine("[DEAFULTGP]")
    [void]$sb.AppendLine("Name=$padName")
    [void]$sb.AppendLine("ShowName=$padName")
    [void]$sb.AppendLine("CmdNum=$cmdNum")
    [void]$sb.AppendLine("GPSetCode_Code1=0_002268")
    [void]$sb.AppendLine("UnitNum=8")
    [void]$sb.AppendLine("KeyGuyToExtern=0")
    [void]$sb.AppendLine("ForceUseDS=0")
    [void]$sb.AppendLine("PadMaxCx=0")
    [void]$sb.AppendLine("PadMaxCy=0")
    [void]$sb.AppendLine("UnSizeMode=0")
    [void]$sb.AppendLine("HQGridNoCode=0")
    [void]$sb.AppendLine("FixedSwitchMode=0")
    [void]$sb.AppendLine("AutoFitMode=0")
    [void]$sb.AppendLine("UserPadFlag=$userFlag")
    [void]$sb.AppendLine("RelType=0")
    [void]$sb.AppendLine("AutoSize=0")

    function Add-BlockStep([int]$step, [int]$splitWhich, [int]$howToSplit, [string]$ratio, [int]$blkFlag, [string]$blkName) {
        [void]$sb.AppendLine("[STEP$step]")
        [void]$sb.AppendLine("SplitWhich=$splitWhich")
        [void]$sb.AppendLine("UnitStr=$blkName")
        [void]$sb.AppendLine("UnitType=HQGRID_UNIT")
        [void]$sb.AppendLine("UnitStyle=HQGRID_ZD")
        [void]$sb.AppendLine("HowToSplit=$howToSplit")
        [void]$sb.AppendLine("SplitRatio=$ratio")
        [void]$sb.AppendLine("ShowGpNo=1")
        [void]$sb.AppendLine("IsLocked=0")
        [void]$sb.AppendLine("Fixed_Width=0")
        [void]$sb.AppendLine("Fixed_Height=0")
        [void]$sb.AppendLine("IsCurrent=1")
        [void]$sb.AppendLine("OneCanShowSwitch=1")
        [void]$sb.AppendLine("ShowRefreshBtn=0")
        [void]$sb.AppendLine("SwitchBarPos=1")
        [void]$sb.AppendLine("SwitchBarScheme=4")
        [void]$sb.AppendLine("GPType=-1")
        [void]$sb.AppendLine("BlockFlag=$blkFlag")
        [void]$sb.AppendLine("UserBlockName=$blkName")
        [void]$sb.AppendLine("ZAFMode=1")
        [void]$sb.AppendLine("LineSelMode=0")
        [void]$sb.AppendLine("GridNoSwitch=0")
        [void]$sb.AppendLine("GridPrivateCol=0")
    }

    $b0 = $blocks[0].name; $b1 = $blocks[1].name; $b2 = $blocks[2].name
    $b3 = $blocks[3].name; $b4 = $blocks[4].name; $b5 = $blocks[5].name

    Add-BlockStep 0 -1 0 "100.0000" 0 $b0

    [void]$sb.AppendLine("[STEP1]")
    [void]$sb.AppendLine("SplitWhich=0")
    [void]$sb.AppendLine("UnitStr=分时图")
    [void]$sb.AppendLine("UnitType=ZST_UNIT")
    [void]$sb.AppendLine("UnitStyle=ZST_BIG")
    [void]$sb.AppendLine("HowToSplit=1")
    [void]$sb.AppendLine("SplitRatio=20.0000")
    [void]$sb.AppendLine("ShowGpNo=1")
    [void]$sb.AppendLine("IsLocked=0")
    [void]$sb.AppendLine("Fixed_Width=380")
    [void]$sb.AppendLine("Fixed_Height=0")
    [void]$sb.AppendLine("IsCurrent=1")
    [void]$sb.AppendLine("ZstYAxisEmpty=1")
    [void]$sb.AppendLine("ZSTManyDay=1")

    Add-BlockStep 2 0 -1 "50.0000" 3 $b3
    Add-BlockStep 3 0  1 "66.6667" 1 $b1
    Add-BlockStep 4 3  1 "50.0000" 2 $b2
    Add-BlockStep 5 2  1 "66.6667" 4 $b4
    Add-BlockStep 6 5  1 "50.0000" 5 $b5

    [void]$sb.AppendLine("[STEP7]")
    [void]$sb.AppendLine("SplitWhich=1")
    [void]$sb.AppendLine("UnitStr=日K分析图")
    [void]$sb.AppendLine("UnitType=FXT_UNIT")
    [void]$sb.AppendLine("UnitStyle=FXT_BIG")
    [void]$sb.AppendLine("HowToSplit=-1")
    [void]$sb.AppendLine("SplitRatio=52.0000")
    [void]$sb.AppendLine("ShowGpNo=1")
    [void]$sb.AppendLine("IsLocked=0")
    [void]$sb.AppendLine("IsCurrent=1")
    [void]$sb.AppendLine("InitShowNum=60")
    [void]$sb.AppendLine("FxtYAxisEmpty=3")
    [void]$sb.AppendLine("WndNum=3")
    [void]$sb.AppendLine("FXPeriod=5")
    [void]$sb.AppendLine("Formula01=MA")
    [void]$sb.AppendLine("Formula02=VOL")
    [void]$sb.AppendLine("Formula03=MACD")

    return $sb.ToString()
}

$bktlPath = Join-Path $padDir 'bktl.sp'
if ((Test-Path $bktlPath) -and -not (Test-Path "$bktlPath.orig_bak")) {
    Copy-Item $bktlPath "$bktlPath.orig_bak" -Force
}
[IO.File]::WriteAllBytes($bktlPath, $gbk.GetBytes((Build-MultiBlockSP "板块同列" 5 0)))
[IO.File]::WriteAllBytes((Join-Path $padDir 'zdybk.sp'), $gbk.GetBytes((Build-MultiBlockSP "自定义多板块" 11 1)))
Write-Output "Updated bktl.sp and zdybk.sp"
