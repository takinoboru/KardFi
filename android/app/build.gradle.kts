plugins {
    id("com.android.application")
    id("org.jetbrains.kotlin.android")
}

import java.util.Properties

val localProps = Properties()
val localPropsFile = rootProject.file("local.properties")
if (localPropsFile.exists()) {
    localPropsFile.inputStream().use { localProps.load(it) }
}

android {
    namespace = "com.kardfi.app"
    compileSdk = 35
    buildToolsVersion = "35.0.0"

    defaultConfig {
        applicationId = "com.kardfi.app"
        minSdk = 28
        targetSdk = 35
        versionCode = 52
        versionName = "0.5.2"

        ndk {
            abiFilters += listOf("arm64-v8a", "armeabi-v7a")
        }
    }

    val ksPath = System.getenv("KARDFI_KEYSTORE_PATH") ?: localProps.getProperty("kardfi.keystore")
    val ksPass = System.getenv("KARDFI_KEYSTORE_PASSWORD") ?: localProps.getProperty("kardfi.keystore.password")
    val keyAliasName = System.getenv("KARDFI_KEY_ALIAS") ?: localProps.getProperty("kardfi.key.alias") ?: "kardfi"
    val keyPassVal = System.getenv("KARDFI_KEY_PASSWORD") ?: localProps.getProperty("kardfi.key.password") ?: ksPass

    signingConfigs {
        if (!ksPath.isNullOrBlank() && rootProject.file(ksPath).exists() && !ksPass.isNullOrBlank()) {
            create("release") {
                storeFile = rootProject.file(ksPath)
                storePassword = ksPass
                keyAlias = keyAliasName
                keyPassword = keyPassVal
            }
        }
    }

    buildTypes {
        release {
            isMinifyEnabled = false
            proguardFiles(
                getDefaultProguardFile("proguard-android-optimize.txt"),
                "proguard-rules.pro"
            )
            signingConfig = signingConfigs.findByName("release") ?: signingConfigs.getByName("debug")
        }
        debug {
            applicationIdSuffix = ".debug"
        }
    }

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    kotlinOptions {
        jvmTarget = "17"
    }

    packaging {
        jniLibs {
            useLegacyPackaging = true
        }
    }
}

dependencies {
    implementation("androidx.core:core-ktx:1.13.1")
    implementation("androidx.appcompat:appcompat:1.7.0")
    implementation("androidx.webkit:webkit:1.12.1")
    implementation("com.google.android.material:material:1.12.0")
}
