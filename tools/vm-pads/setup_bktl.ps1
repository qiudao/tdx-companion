# UTF-8 with BOM recommended on Windows PowerShell 5.1 (apply-vm.sh ensures BOM on push)
param(
    [string]$ConfigPath = "C:\new_tdx\vm_pads_config.json",
    [switch]$NoRelaunch
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$gbk = [System.Text.Encoding]::GetEncoding('gbk')

$cfg = Get-Content -Path $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$tdxRoot  = $cfg.tdx_root
$tdxExe   = $cfg.tdx_exe
$blkDir   = Join-Path $tdxRoot 'blocknew'
$padDir   = Join-Path $tdxRoot 'pad'
$cfgPath  = Join-Path $blkDir 'blocknew.cfg'
$bktlPath = Join-Path $padDir ($cfg.pad_slot + '.sp')

# 1. Force stop only target tdxw.exe so in-memory blocknew.cfg / bktl.sp won't overwrite on exit
$procs = Get-Process -Name TdxW -ErrorAction SilentlyContinue | Where-Object { $_.Path -ieq $tdxExe }
foreach ($p in $procs) {
    Stop-Process -Id $p.Id -Force
    Write-Output ("STOPPED_TDXW=" + $p.Id)
}
Start-Sleep -Milliseconds 700

# 2. One-time backups
if ((Test-Path $cfgPath) -and -not (Test-Path "$cfgPath.orig_bak")) {
    Copy-Item $cfgPath "$cfgPath.orig_bak" -Force
}
if ((Test-Path $bktlPath) -and -not (Test-Path "$bktlPath.orig_bak")) {
    Copy-Item $bktlPath "$bktlPath.orig_bak" -Force
}

# 3. Parse existing blocknew.cfg (120 bytes per record) and upsert managed_blocks without touching existing blocks
$orig = if (Test-Path $cfgPath) { [IO.File]::ReadAllBytes($cfgPath) } else { [byte[]]@() }
$records = New-Object System.Collections.Generic.List[byte[]]
for ($i = 0; $i + 120 -le $orig.Length; $i += 120) {
    $rec = New-Object byte[] 120
    [Array]::Copy($orig, $i, $rec, 0, 120)
    $records.Add($rec)
}

function Get-BlockName([byte[]]$rec) {
    return $gbk.GetString($rec, 0, 50).Split([char]0)[0]
}
function Get-BlockCode([byte[]]$rec) {
    return [System.Text.Encoding]::ASCII.GetString($rec, 50, 70).Split([char]0)[0]
}
function Find-BlockIndexByName([string]$name) {
    for ($i = 0; $i -lt $records.Count; $i++) {
        if ((Get-BlockName $records[$i]) -eq $name) { return $i }
    }
    return -1
}

foreach ($mb in @($cfg.managed_blocks)) {
    $blkFile = Join-Path $blkDir ($mb.code + '.blk')
    $preserve = ($mb.PSObject.Properties['preserve_if_exists'] -and $mb.preserve_if_exists -and (Test-Path $blkFile))
    if (-not $preserve) {
        $keys = @($mb.stocks | ForEach-Object { $_.key })
        $blkContent = if ($keys.Count -gt 0) { "`r`n" + ($keys -join "`r`n") + "`r`n" } else { "" }
        [IO.File]::WriteAllText($blkFile, $blkContent, [System.Text.Encoding]::ASCII)
    }

    $newRec = New-Object byte[] 120
    $nb = $gbk.GetBytes($mb.name)
    [Array]::Copy($nb, 0, $newRec, 0, [Math]::Min($nb.Length, 49))
    $cb = [System.Text.Encoding]::ASCII.GetBytes($mb.code)
    [Array]::Copy($cb, 0, $newRec, 50, [Math]::Min($cb.Length, 69))

    $existIdx = -1
    for ($i = 0; $i -lt $records.Count; $i++) {
        if ((Get-BlockCode $records[$i]) -eq $mb.code) { $existIdx = $i; break }
    }
    if ($existIdx -ge 0) {
        $records[$existIdx] = $newRec
    } else {
        $records.Add($newRec)
        $existIdx = $records.Count - 1
    }
    $cnt = if (Test-Path $blkFile) { (Get-Content $blkFile | Where-Object { $_.Trim() -ne '' }).Count } else { 0 }
    Write-Output ("UPSERT_BLOCK[{0}] {1} ({2}.blk): {3} stocks" -f $existIdx, $mb.name, $mb.code, $cnt)
}

$ms = New-Object System.IO.MemoryStream
foreach ($rec in $records) { $ms.Write($rec, 0, 120) }
[IO.File]::WriteAllBytes($cfgPath, $ms.ToArray())
Write-Output ("WROTE_BLOCKNEW_CFG=" + $ms.Length + " bytes (" + $records.Count + " blocks)")

# 4. Helper to emit an HQGRID_UNIT pane
function Build-GridStep([int]$step, [int]$splitWhich, [int]$howToSplit, [string]$ratio, [string]$unitStr, [string]$unitStyle, [int]$gpType, [int]$blkFlag, [string]$userBlkName, [int]$zafMode, [int]$privCol, [string]$colStr, [int]$canSwitch) {
    $swBar = if ($canSwitch -eq 1) { 1 } else { 0 }
    $swSch = if ($canSwitch -eq 1) { 4 } else { 0 }
    $ubLine = if ($userBlkName) { "UserBlockName=$userBlkName`r`n" } else { "" }
    return @"
[STEP$step]
SplitWhich=$splitWhich
UnitStr=$unitStr
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=$unitStyle
HowToSplit=$howToSplit
SplitRatio=$ratio
ShowGpNo=1
IsLocked=0
Fixed_Width=0
Fixed_Height=0
IsCurrent=1
OneCanShowSwitch=$canSwitch
ShowRefreshBtn=0
SwitchBarPos=$swBar
SwitchBarScheme=$swSch
GPType=$gpType
BlockFlag=$blkFlag
${ubLine}ZAFMode=$zafMode
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=$privCol
ColString=$colStr
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
"@
}

$lay = $cfg.layout
$watchBlocks = @($lay.col3_watch_blocks)
if ($watchBlocks.Count -ne 3) { throw "col3_watch_blocks must have exactly 3 block names" }

$bfFocus   = Find-BlockIndexByName $lay.col4_focus_full_height_block
$bfBotLeft = Find-BlockIndexByName $lay.bottom_left_block
$bfTopMid  = Find-BlockIndexByName $lay.top_mid_block
$bfBotMid  = Find-BlockIndexByName $lay.bottom_mid_block
$bfW0      = Find-BlockIndexByName $watchBlocks[0]
$bfW1      = Find-BlockIndexByName $watchBlocks[1]
$bfW2      = Find-BlockIndexByName $watchBlocks[2]

foreach ($pair in @(@($lay.col4_focus_full_height_block,$bfFocus), @($watchBlocks[0],$bfW0), @($watchBlocks[1],$bfW1), @($watchBlocks[2],$bfW2))) {
    if ($pair[1] -lt 0) { throw "Block not found in blocknew.cfg: $($pair[0])" }
}

$tl = $lay.top_left_board
$rightRatio = "{0:F4}" -f [double]$lay.right_chart_ratio
$rightW     = [int]$lay.right_chart_fixed_width

# 4 equal block columns (left 2x2 + col3 3-row watch blocks + col4 full-height focus) + right ZST/FXT (UnitNum=10)
$header = @"
[DEAFULTGP]
Name=$($cfg.pad_name)
ShowName=
CmdNum=5
GPSetCode_Code1=0_002104
GPSetCode_Code2=1_600801
GPSetCode_Code3=1_600802
GPSetCode_Code4=1_600803
GPSetCode_Code5=1_600804
GPSetCode_Code6=1_600805
GPSetCode_Code7=0_002122
GPSetCode_Code8=1_600807
GPSetCode_Code9=1_600808
GPSetCode_Code10=1_600809
GPSetCode_Code11=1_600810
GPSetCode_Code12=1_600811
GPSetCode_Code13=1_600812
GPSetCode_Code14=0_002241
GPSetCode_Code15=1_600814
GPSetCode_Code16=1_600815
GPSetCode_Code17=1_600816
GPSetCode_Code18=1_600817
GPSetCode_Code19=1_600818
GPSetCode_Code20=1_600819
GPSetCode_Code21=0_002136
UnitNum=10
KeyGuyToExtern=0
ForceUseDS=0
PadMaxCx=0
PadMaxCy=0
PadHelpStr=
PadHelpUrl=
HasProcessBtn=0
UnSizeMode=0
HQGridNoCode=0
crTipWord=0
FixedSwitchMode=0
AutoFitMode=0
UserPadFlag=0
RelType=0
RelType2=0
RelType1For2=0
RelType2For1=0
CTPGroupType=0
AutoSize=0
HideAreaByUnitStr=
"@

$tlBlockFlag = if ($tl.PSObject.Properties['block_flag']) { [int]$tl.block_flag } else { -1 }
$tlCanSwitch = if ($tl.PSObject.Properties['can_switch']) { [int]$tl.can_switch } else { 0 }
$tlPrivCol   = if ($tl.PSObject.Properties['priv_col'])   { [int]$tl.priv_col }   else { 0 }
$step0 = Build-GridStep 0 -1 0 '100.0000' $tl.title $tl.unit_style ([int]$tl.gp_type) $tlBlockFlag '' ([int]$tl.zaf_mode) $tlPrivCol ([string]$tl.col_string) $tlCanSwitch

$step1 = @"
[STEP1]
SplitWhich=0
UnitStr=分时图
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=ZST_UNIT
UnitStyle=ZST_BIG
HowToSplit=1
SplitRatio=$rightRatio
ShowGpNo=1
IsLocked=0
Fixed_Width=$rightW
Fixed_Height=0
IsCurrent=1
OneCanShowSwitch=0
ShowRefreshBtn=0
SwitchBarPos=0
SwitchBarScheme=0
ZstYAxisEmpty=1
ZstStyle=0
ZstUnitSwitch=0
ZSTManyDay=1
ManyDayZST=0
ZBWinNum=0
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ZstAuction=0
"@

# Split left 4-col area 50/50 -> STEP0 (cols 1-2), STEP2 (cols 3-4)
# STEP2 becomes Col 3 Row 1 (watchBlocks[0]) after STEP3 splits off Col 4
$step2 = Build-GridStep 2 0 1 '50.0000' $watchBlocks[0] 'HQGRID_ZD' -1 $bfW0 $watchBlocks[0] 0 0 '' 1
# Split STEP2 50/50 -> STEP2 (col 3 -> 3-row watch), STEP3 (col 4 -> 100% full-height focus block: 网络安全)
$step3 = Build-GridStep 3 2 1 '50.0000' $lay.col4_focus_full_height_block 'HQGRID_ZD' -1 $bfFocus $lay.col4_focus_full_height_block 0 0 '' 1
# Split STEP0 (cols 1-2) vertically 50/50 -> STEP0 (top), STEP4 (bottom)
$step4 = Build-GridStep 4 0 -1 '50.0000' '固定市场' 'HQGRID_ZD' -1 $bfBotLeft $lay.bottom_left_block 0 0 '' 0
# Split top row (cols 1-2) 50/50 -> STEP0 (col 1 top), STEP5 (col 2 top)
$step5 = Build-GridStep 5 0 1 '50.0000' '固定市场' 'HQGRID_ZD' -1 $bfTopMid $lay.top_mid_block 0 0 '' 0
# Split bottom row (cols 1-2) 50/50 -> STEP4 (col 1 bottom), STEP6 (col 2 bottom)
$step6 = Build-GridStep 6 4 1 '50.0000' '固定市场' 'HQGRID_ZD' -1 $bfBotMid $lay.bottom_mid_block 0 0 '' 0
# Split col 3 (STEP2) into 3 equal rows: top (STEP2=watch0), mid (STEP7=watch1), bottom (STEP8=watch2)
$step7 = Build-GridStep 7 2 -1 '66.6667' $watchBlocks[1] 'HQGRID_ZD' -1 $bfW1 $watchBlocks[1] 0 0 '' 1
$step8 = Build-GridStep 8 7 -1 '50.0000' $watchBlocks[2] 'HQGRID_ZD' -1 $bfW2 $watchBlocks[2] 0 0 '' 1

$step9 = @"
[STEP9]
SplitWhich=1
UnitStr=分析图
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=FXT_UNIT
UnitStyle=FXT_BIG
HowToSplit=-1
SplitRatio=50.0000
ShowGpNo=1
IsLocked=0
Fixed_Width=0
Fixed_Height=0
IsCurrent=1
OneCanShowSwitch=0
ShowRefreshBtn=0
SwitchBarPos=0
SwitchBarScheme=0
InitShowNum=40
FxtYAxisEmpty=3
WndNum=3
FXPeriod=5
Formula01=MA
Formula02=VOL
Formula03=MACD
FxtColorIndex=
FxtExpIndex=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
FxtUnitLockInit=1
"@

$sp = (@($header, $step0, $step1, $step2, $step3, $step4, $step5, $step6, $step7, $step8, $step9) -join "`r`n") + "`r`n"
$sp = $sp -replace "(`r`n){2,}", "`r`n"
[IO.File]::WriteAllBytes($bktlPath, $gbk.GetBytes($sp))
Write-Output ("WROTE_PAD=" + $bktlPath + " (" + (Get-Item $bktlPath).Length + " bytes, UnitNum=10)")

if (-not $NoRelaunch) {
    explorer.exe $tdxExe
    Write-Output "LAUNCHED_TDXW=OK"
}
