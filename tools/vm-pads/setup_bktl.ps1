# UTF-8 with BOM recommended on Windows PowerShell 5.1 (apply-vm.sh ensures BOM on push)
param(
    [string]$ConfigPath = "C:\new_tdx\vm_pads_config.json",
    [switch]$NoRelaunch
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$gbk = [System.Text.Encoding]::GetEncoding('gbk')

$cfg = Get-Content -Path $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$tdxRoot = $cfg.tdx_root
$tdxExe  = $cfg.tdx_exe
$blkDir  = Join-Path $tdxRoot 'blocknew'
$padDir  = Join-Path $tdxRoot 'pad'
$cfgPath = Join-Path $blkDir 'blocknew.cfg'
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
    $keys = @($mb.stocks | ForEach-Object { $_.key })
    $blkContent = if ($keys.Count -gt 0) { "`r`n" + ($keys -join "`r`n") + "`r`n" } else { "" }
    [IO.File]::WriteAllText($blkFile, $blkContent, [System.Text.Encoding]::ASCII)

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
    Write-Output ("UPSERT_BLOCK[{0}] {1} ({2}.blk): {3} stocks" -f $existIdx, $mb.name, $mb.code, $keys.Count)
}

$ms = New-Object System.IO.MemoryStream
foreach ($rec in $records) { $ms.Write($rec, 0, 120) }
[IO.File]::WriteAllBytes($cfgPath, $ms.ToArray())
Write-Output ("WROTE_BLOCKNEW_CFG=" + $ms.Length + " bytes (" + $records.Count + " blocks)")

# 4. Resolve BlockFlag indices for bktl.sp panes
$lay = $cfg.layout
$bfFocus   = Find-BlockIndexByName $lay.focus_full_height_block
$bfBotLeft = Find-BlockIndexByName $lay.bottom_left_block
$bfTopMid  = Find-BlockIndexByName $lay.top_mid_block
$bfBotMid  = Find-BlockIndexByName $lay.bottom_mid_block
if ($bfFocus -lt 0) { throw "Focus block not found in blocknew.cfg: $($lay.focus_full_height_block)" }

$tl = $lay.top_left_board
$rightRatio = "{0:F4}" -f [double]$lay.right_chart_ratio
$rightW     = [int]$lay.right_chart_fixed_width
$focusRatio = "{0:F4}" -f [double]$lay.focus_column_ratio

$sp = @"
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
UnitNum=7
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
[STEP0]
SplitWhich=-1
UnitStr=$($tl.title)
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=$($tl.unit_style)
HowToSplit=0
SplitRatio=100.0000
ShowGpNo=1
IsLocked=0
Fixed_Width=0
Fixed_Height=0
IsCurrent=1
OneCanShowSwitch=1
ShowRefreshBtn=0
SwitchBarPos=1
SwitchBarScheme=4
GPType=$($tl.gp_type)
BlockFlag=-1
ZAFMode=$($tl.zaf_mode)
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=1
ColString=$($tl.col_string)
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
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
[STEP2]
SplitWhich=0
UnitStr=固定市场
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=HQGRID_ZD
HowToSplit=1
SplitRatio=$focusRatio
ShowGpNo=1
IsLocked=0
Fixed_Width=0
Fixed_Height=0
IsCurrent=1
OneCanShowSwitch=0
ShowRefreshBtn=0
SwitchBarPos=0
SwitchBarScheme=0
GPType=-1
BlockFlag=$bfFocus
UserBlockName=$($lay.focus_full_height_block)
ZAFMode=0
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=0
ColString=
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
[STEP3]
SplitWhich=0
UnitStr=固定市场
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=HQGRID_ZD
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
GPType=-1
BlockFlag=$bfBotLeft
UserBlockName=$($lay.bottom_left_block)
ZAFMode=0
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=0
ColString=
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
[STEP4]
SplitWhich=0
UnitStr=固定市场
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=HQGRID_ZD
HowToSplit=1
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
GPType=-1
BlockFlag=$bfTopMid
UserBlockName=$($lay.top_mid_block)
ZAFMode=0
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=0
ColString=
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
[STEP5]
SplitWhich=3
UnitStr=固定市场
UnitStr_Long=
UnitDesc=
UnitGlStr=
UnitType=HQGRID_UNIT
UnitStyle=HQGRID_ZD
HowToSplit=1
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
GPType=-1
BlockFlag=$bfBotMid
UserBlockName=$($lay.bottom_mid_block)
ZAFMode=0
LineSelMode=0
GridNoSwitch=0
GridPrivateCol=0
ColString=
MoreUnitDataInfo=
UnitInClass1=
Hided_Width=0
Hided_Height=0
CollapseFlag=0
FoldArrowFlag=0
ColBaseMode=0
[STEP6]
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

$sp = $sp -replace "`r?`n", "`r`n"
[IO.File]::WriteAllBytes($bktlPath, $gbk.GetBytes($sp))
Write-Output ("WROTE_PAD=" + $bktlPath + " (" + (Get-Item $bktlPath).Length + " bytes)")

if (-not $NoRelaunch) {
    explorer.exe $tdxExe
    Write-Output "LAUNCHED_TDXW=OK"
}
