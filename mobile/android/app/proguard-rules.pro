# WorkManager's database is created by reflection; R8 removes its constructor otherwise.
-keep class * extends androidx.room.RoomDatabase { <init>(); }
