# WorkManager's database is created by reflection; R8 removes its constructor otherwise.
-keep class * extends androidx.room.RoomDatabase { <init>(); }
# zstd-jni's native code finds its Java classes and fields by name.
-keep class com.github.luben.zstd.** { *; }
