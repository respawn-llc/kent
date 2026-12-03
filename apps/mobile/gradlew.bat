@echo off
setlocal
set "MOBILE_JAVA=java.exe"
if defined JAVA_HOME set "MOBILE_JAVA=%JAVA_HOME:"=%\bin\java.exe"
"%MOBILE_JAVA%" "%~dp0gradle\CheckLauncher.java" "%~dp0build.properties"
if errorlevel 1 exit /b %errorlevel%
call "%~dp0gradle\wrapper\gradlew.bat" %*
exit /b %errorlevel%
