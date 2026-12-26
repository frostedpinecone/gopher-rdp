# Text window of the gopher-rdp Windows VM, for Windows PowerShell 5.1.
#
# Opens a window with one text box that covers the top left 400x300 pixels of the screen
# and stays on top, for checks that need a program's own paste menu or an input method.
# Every change is written to text.log beside this file, once the window has been active
# with its own layout for a second: the first line is the input language the window types
# with, the rest is the box's text. -Layout selects that
# language by its tag, and with ja-JP the box turns the Japanese input method on in its
# Hiragana mode. The wintest package starts the window through the agent and stops it by
# its title.

param([string]$Layout = 'en-US')

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing

$log = Join-Path $PSScriptRoot 'text.log'
$utf8 = New-Object System.Text.UTF8Encoding($false)
$language = [System.Windows.Forms.InputLanguage]::FromCulture([Globalization.CultureInfo]::GetCultureInfo($Layout))

$form = New-Object System.Windows.Forms.Form
$form.Text = 'gopher-rdp text'
$form.FormBorderStyle = 'None'
$form.StartPosition = 'Manual'
$form.Location = New-Object System.Drawing.Point 0, 0
$form.Size = New-Object System.Drawing.Size 400, 300
$form.TopMost = $true
$box = New-Object System.Windows.Forms.TextBox
$box.Multiline = $true
$box.Dock = 'Fill'
$form.Controls.Add($box)

# The timer writes the state, and tries again on its next tick when a write fails because
# something else has the file open. Windows gives an activated window the session's input
# language a moment later, so the timer selects the window's own whenever it finds another.
$script:written = $null
$script:activeTicks = 0
$timer = New-Object System.Windows.Forms.Timer
$timer.Interval = 50
$timer.Add_Tick({
    if ([System.Windows.Forms.Form]::ActiveForm -eq $form -and $null -ne $language) {
        if ([System.Windows.Forms.InputLanguage]::CurrentInputLanguage.Handle -ne $language.Handle) {
            [System.Windows.Forms.InputLanguage]::CurrentInputLanguage = $language
            $script:activeTicks = 0
        }
        $script:activeTicks++
        if ($Layout -eq 'ja-JP' -and $script:activeTicks -eq 20) {
            # The input method takes a mode only once it has loaded for the window.
            $box.ImeMode = 'Off'
            $box.ImeMode = 'Hiragana'
        }
    }
    if ($script:activeTicks -lt 25) {
        return # not ready to type into
    }
    $state = [System.Windows.Forms.InputLanguage]::CurrentInputLanguage.Culture.Name + "`n" + $box.Text
    if ($state -cne $script:written) {
        try {
            [IO.File]::WriteAllText($log, $state, $utf8)
            $script:written = $state
        } catch [IO.IOException] { }
    }
})
$form.Add_Shown({
    [IO.File]::WriteAllText($log, '', $utf8) # the sign that the window is open
    $form.Activate()
    $timer.Start()
})
[System.Windows.Forms.Application]::Run($form)
