import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Arrays;
import java.util.Properties;
import org.gradle.wrapper.GradleWrapperMain;

class MobileGradle {
    public static void main(String[] args) throws Exception {
        var settings = new Properties();
        try (var reader = Files.newBufferedReader(Path.of(args[0]))) {
            settings.load(reader);
        }
        int required = Integer.parseInt(settings.getProperty("GRADLE_JAVA_VERSION"));
        int actual = Runtime.version().feature();
        if (actual != required) {
            System.err.printf("Mobile Gradle requires a Java %d launcher, but selected Java %d. Set JAVA_HOME or select Java %d with jenv.%n",
                required, actual, required);
            System.exit(1);
        }
        GradleWrapperMain.main(Arrays.copyOfRange(args, 1, args.length));
    }
}
