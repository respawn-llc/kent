@echo off
setlocal
set "MOBILE_JAVA=java.exe"
if defined JAVA_HOME set "MOBILE_JAVA=%JAVA_HOME:"=%\bin\java.exe"
"%MOBILE_JAVA%" --enable-native-access=ALL-UNNAMED "-Dorg.gradle.appname=gradlew" -cp "%~dp0gradle\wrapper\gradle-wrapper.jar" "%~dp0gradle\MobileGradle.java" "%~dp0build.properties" %*
exit /b %errorlevel%
