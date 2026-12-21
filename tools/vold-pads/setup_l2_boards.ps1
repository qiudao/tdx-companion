# UTF-8 with BOM recommended on Windows PowerShell 5.1 (apply-vold.sh ensures BOM on push)
param(
    [string]$ConfigPath = "C:\new_tdx\vold_pads_config.json",
    [string]$TdxRoot    = "C:\new_tdx\T0002",
    [switch]$Activate
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$gbk = [System.Text.Encoding]::GetEncoding('gbk')

$cfg = Get-Content -Path $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$stocks = @($cfg.l2_boards_stocks)
if ($stocks.Count -lt 1 -or $stocks.Count -gt 20) {
    throw "l2_boards_stocks must contain 1..20 stocks (got $($stocks.Count)); slot #N+1 is reserved for right-side boards."
}
$reserve = $cfg.l2_boards_right_reserve
$n = $stocks.Count
$reserveGp = $n + 1
$unitNum = $n + 2

# Choose balanced grid rows x cols for Left 64% L2 area
$cols = if ($n -le 6) { 3 } elseif ($n -le 12) { 5 } else { 5 }
$rows = [int][Math]::Ceiling($n / [double]$cols)

$sb = New-Object System.Text.StringBuilder
[void]$sb.AppendLine("[DEAFULTGP]")
[void]$sb.AppendLine("Name=主板双创")
[void]$sb.AppendLine("ShowName=涨停成交L2")
[void]$sb.AppendLine("CmdNum=4")
for ($i = 0; $i -lt $n; $i++) {
    [void]$sb.AppendLine(("GPSetCode_Code{0}={1}" -f ($i + 1), $stocks[$i].key))
}
[void]$sb.AppendLine(("GPSetCode_Code{0}={1}" -f $reserveGp, $reserve.key))
[void]$sb.AppendLine("UnitNum=$unitNum")
[void]$sb.AppendLine("KeyGuyToExtern=0")
[void]$sb.AppendLine("ForceUseDS=0")
[void]$sb.AppendLine("PadMaxCx=0")
[void]$sb.AppendLine("PadMaxCy=0")
[void]$sb.AppendLine("UnSizeMode=0")
[void]$sb.AppendLine("HQGridNoCode=0")
[void]$sb.AppendLine("FixedSwitchMode=0")
[void]$sb.AppendLine("AutoFitMode=0")
[void]$sb.AppendLine("UserPadFlag=0")
[void]$sb.AppendLine("RelType=0")
[void]$sb.AppendLine("AutoSize=0")

function Emit-Ord([int]$step, [int]$sw, [int]$how, [double]$ratio, [int]$gp) {
    [void]$sb.AppendLine(("[STEP{0}]" -f $step))
    [void]$sb.AppendLine(("SplitWhich={0}" -f $sw))
    [void]$sb.AppendLine(("UnitStr=L2_{0}" -f $gp))
    [void]$sb.AppendLine("UnitType=ORDER_UNIT")
    [void]$sb.AppendLine("UnitStyle=TICK_BIG")
    [void]$sb.AppendLine(("HowToSplit={0}" -f $how))
    [void]$sb.AppendLine(("SplitRatio={0:F4}" -f $ratio))
    [void]$sb.AppendLine(("ShowGpNo={0}" -f $gp))
    [void]$sb.AppendLine("IsLocked=0")
    [void]$sb.AppendLine("Fixed_Width=0")
    [void]$sb.AppendLine("Fixed_Height=0")
    [void]$sb.AppendLine("IsCurrent=1")
    [void]$sb.AppendLine("OneCanShowSwitch=0")
    [void]$sb.AppendLine("ShowRefreshBtn=0")
    [void]$sb.AppendLine("SwitchBarPos=0")
    [void]$sb.AppendLine("SwitchBarScheme=0")
}

# CRITICAL: STEP0 MUST be ORDER_UNIT so Tongdaxin activates multi-stock L2 subscription for the whole pad!
Emit-Ord 0 -1 0 100.0 1

# STEP1: Right-Top 36% -> 当日涨停榜 (HQGRID_AG sorted by 涨幅%↓, isolated on $reserveGp)
[void]$sb.AppendLine("[STEP1]")
[void]$sb.AppendLine("SplitWhich=0")
[void]$sb.AppendLine("UnitStr=当日涨停榜(涨幅↓)")
[void]$sb.AppendLine("UnitType=HQGRID_UNIT")
[void]$sb.AppendLine("UnitStyle=HQGRID_AG")
[void]$sb.AppendLine("HowToSplit=1")
[void]$sb.AppendLine("SplitRatio=36.0000")
[void]$sb.AppendLine("ShowGpNo=$reserveGp")
[void]$sb.AppendLine("IsLocked=0")
[void]$sb.AppendLine("Fixed_Width=0")
[void]$sb.AppendLine("Fixed_Height=0")
[void]$sb.AppendLine("IsCurrent=1")
[void]$sb.AppendLine("OneCanShowSwitch=1")
[void]$sb.AppendLine("ShowRefreshBtn=0")
[void]$sb.AppendLine("SwitchBarPos=1")
[void]$sb.AppendLine("SwitchBarScheme=4")
[void]$sb.AppendLine("GPType=6")
[void]$sb.AppendLine("BlockFlag=-1")
[void]$sb.AppendLine("ZAFMode=1")
[void]$sb.AppendLine("LineSelMode=0")
[void]$sb.AppendLine("GridNoSwitch=0")
[void]$sb.AppendLine("GridPrivateCol=1")
[void]$sb.AppendLine("ColString=14|6|10|36|35|9|")

# STEP2: Right-Bottom 50% -> 全市场成交额榜 (总金额 col 1, isolated on $reserveGp)
[void]$sb.AppendLine("[STEP2]")
[void]$sb.AppendLine("SplitWhich=1")
[void]$sb.AppendLine("UnitStr=全市场成交额榜")
[void]$sb.AppendLine("UnitType=HQGRID_UNIT")
[void]$sb.AppendLine("UnitStyle=HQGRID_AG")
[void]$sb.AppendLine("HowToSplit=-1")
[void]$sb.AppendLine("SplitRatio=50.0000")
[void]$sb.AppendLine("ShowGpNo=$reserveGp")
[void]$sb.AppendLine("IsLocked=0")
[void]$sb.AppendLine("Fixed_Width=0")
[void]$sb.AppendLine("Fixed_Height=0")
[void]$sb.AppendLine("IsCurrent=1")
[void]$sb.AppendLine("OneCanShowSwitch=1")
[void]$sb.AppendLine("ShowRefreshBtn=0")
[void]$sb.AppendLine("SwitchBarPos=1")
[void]$sb.AppendLine("SwitchBarScheme=4")
[void]$sb.AppendLine("GPType=6")
[void]$sb.AppendLine("BlockFlag=-1")
[void]$sb.AppendLine("ZAFMode=1")
[void]$sb.AppendLine("LineSelMode=0")
[void]$sb.AppendLine("GridNoSwitch=0")
[void]$sb.AppendLine("GridPrivateCol=1")
[void]$sb.AppendLine("ColString=10|14|6|36|35|9|")

# Split STEP0 into $rows x $cols grid for all $n ORDER_UNIT panes (ShowGpNo=1..$n)
$rowHeads = New-Object int[] $rows
$rowHeads[0] = 0
$nextStep = 3
$nextGp = 2
$curRow = 0
for ($r = 1; $r -lt $rows; $r++) {
    $remain = $rows - $r
    $ratio = (100.0 * $remain) / ($remain + 1.0)
    $st = $nextStep++; $gp = $nextGp++
    Emit-Ord $st $curRow -1 $ratio $gp
    $rowHeads[$r] = $st
    $curRow = $st
}
for ($r = 0; $r -lt $rows; $r++) {
    $curCol = $rowHeads[$r]
    # How many columns left to place on this row?
    $rowMax = if ($r -lt $rows - 1) { $cols } else { $n - ($rows - 1) * $cols }
    if ($rowMax -lt 1) { $rowMax = 1 }
    for ($c = 1; $c -lt $rowMax; $c++) {
        if ($nextGp -gt $n) { break }
        $remain = $rowMax - $c
        $ratio = (100.0 * $remain) / ($remain + 1.0)
        $st = $nextStep++; $gp = $nextGp++
        Emit-Ord $st $curCol 1 $ratio $gp
        $curCol = $st
    }
}

$slot = if ($cfg.l2_boards_slot) { $cfg.l2_boards_slot } else { "zbsc" }
$spPath = Join-Path (Join-Path $TdxRoot "pad") ($slot + ".sp")
if ((Test-Path $spPath) -and -not (Test-Path "$spPath.orig_bak")) {
    Copy-Item $spPath "$spPath.orig_bak" -Force
}
[IO.File]::WriteAllBytes($spPath, $gbk.GetBytes($sb.ToString()))
Write-Output ("Wrote {0}: stocks={1}, units={2} ({3}x{4} L2 + 2 right boards)" -f $spPath, $n, $nextStep, $rows, $cols)

if ($Activate) {
    Add-Type -AssemblyName System.Windows.Forms
    $p = Get-Process tdxw -EA SilentlyContinue | Where-Object { $_.Path -like 'C:\new_tdx*' } | Select-Object -First 1
    if ($p) {
        $ws = New-Object -ComObject WScript.Shell
        $ws.AppActivate($p.Id) | Out-Null
        Start-Sleep -Milliseconds 300
        [System.Windows.Forms.SendKeys]::SendWait('bktl')
        Start-Sleep -Milliseconds 500
        [System.Windows.Forms.SendKeys]::SendWait('{ENTER}')
        Start-Sleep -Seconds 1
        $ws.AppActivate($p.Id) | Out-Null
        Start-Sleep -Milliseconds 300
        [System.Windows.Forms.SendKeys]::SendWait($slot)
        Start-Sleep -Milliseconds 600
        [System.Windows.Forms.SendKeys]::SendWait('{ENTER}')
        Write-Output ("Activated pad slot: {0}" -f $slot)
    }
}
